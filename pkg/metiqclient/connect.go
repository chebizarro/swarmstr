package metiqclient

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"metiq/internal/gateway/protocol"
)

// Options configures one connection generation. A zero protocol range requests v4.
type Options struct {
	Endpoint string
	// FIPSInterface optionally requires a specific local sidecar TUN for DialFIPS.
	FIPSInterface                  string
	MinProtocol, MaxProtocol       int
	Client                         ClientMetadata
	Role                           string
	Scopes, Capabilities, Commands []string
	Credentials                    func(context.Context) (Credentials, error)
	DeviceSigner                   DeviceSigner
	// StoreDeviceToken persists a token delivered by successful first-run pairing.
	StoreDeviceToken func(context.Context, string) error
}

// ClientMetadata identifies the client to the gateway.
type ClientMetadata struct {
	ID, DisplayName, Version, Platform, DeviceFamily, ModelIdentifier, Mode, InstanceID string
}

// Credentials are obtained afresh on each Dial. Transport trust and storage are
// the caller's responsibility; use wss outside trusted local transports.
type Credentials struct{ Token, DeviceToken, Password, BootstrapToken string }

// DeviceSigner supplies a raw Ed25519 public key and signs the canonical
// connect v3 message, returning a raw Ed25519 signature.
type DeviceSigner interface {
	PublicKey(context.Context) (ed25519.PublicKey, error)
	Sign(context.Context, []byte) ([]byte, error)
}

// FeatureSet reports the negotiated protocol, advertised capabilities and
// granted role/scopes. Requested privileges need not match granted privileges.
type FeatureSet struct {
	ServerVersion     string `json:"-"`
	Protocol          int
	Methods           []string           `json:"methods"`
	Events            []string           `json:"events"`
	MethodDescriptors []MethodDescriptor `json:"methodDescriptors"`
	ChatHistoryDelta  bool               `json:"chatHistoryDelta"`
	MemoryHistory     bool               `json:"memoryHistory"`
	Role              string
	Scopes            []string
}

// MethodDescriptor describes the server's dispatch policy for a method.
type MethodDescriptor struct {
	Name, Scope, Since, Startup string
	ControlPlaneWrite           bool
}

const readLimit = 16 << 20

// Dial completes challenge, connect and hello-ok before returning. ctx only
// governs dialing; Close owns the resulting client's lifetime.
func Dial(ctx context.Context, opts Options) (*Client, error) {
	if opts.MinProtocol == 0 && opts.MaxProtocol == 0 {
		opts.MinProtocol, opts.MaxProtocol = 4, 4
	}
	if opts.MinProtocol < 1 || opts.MinProtocol > opts.MaxProtocol {
		return nil, fmt.Errorf("connect: invalid protocol range")
	}
	return dialGateway(ctx, opts, nil)
}

// DialLocal restricts private bootstrap credentials to a literal loopback
// endpoint, excluding proxies and redirects before the v4 handshake.
func DialLocal(ctx context.Context, opts Options) (*Client, error) {
	if !LocalEndpoint(opts.Endpoint) {
		return nil, fmt.Errorf("invalid local gateway endpoint")
	}
	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	opts.MinProtocol, opts.MaxProtocol = 4, 4
	return dialGateway(ctx, opts, &websocket.DialOptions{HTTPClient: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}})
}

// LocalEndpoint accepts only an explicit TCP port on a literal loopback IP.
func LocalEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	port, portErr := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && ip.Zone() == "" && ip.IsLoopback() && portErr == nil && port > 0
}

func dialGateway(ctx context.Context, opts Options, dialOpts *websocket.DialOptions) (*Client, error) {
	conn, _, err := websocket.Dial(ctx, opts.Endpoint, dialOpts)
	if err != nil {
		return nil, fmt.Errorf("dial gateway websocket %s: %w", opts.Endpoint, err)
	}
	conn.SetReadLimit(readLimit)
	features, err := handshake(ctx, conn, opts)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return newClient(conn, features), nil
}

func handshake(ctx context.Context, conn *websocket.Conn, opts Options) (FeatureSet, error) {
	var challenge protocol.EventFrame
	if err := wsjson.Read(ctx, conn, &challenge); err != nil {
		return FeatureSet{}, fmt.Errorf("read gateway challenge: %w", err)
	}
	var payload struct{ Nonce string }
	if challenge.Type != protocol.FrameTypeEvent || challenge.Event != "connect.challenge" ||
		json.Unmarshal(challenge.Payload, &payload) != nil || strings.TrimSpace(payload.Nonce) == "" {
		return FeatureSet{}, &classifiedError{error: fmt.Errorf("gateway sent %q instead of connect.challenge", challenge.Event), class: ErrProtocol}
	}
	params, err := connectParams(ctx, opts, payload.Nonce)
	if err != nil {
		return FeatureSet{}, err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return FeatureSet{}, err
	}
	if err := writeRequest(ctx, conn, "connect", "connect", raw); err != nil {
		return FeatureSet{}, fmt.Errorf("connect: write request: %w", err)
	}
	for {
		f, err := readFrame(ctx, conn)
		if err != nil {
			return FeatureSet{}, fmt.Errorf("connect: read response: %w", err)
		}
		if f.Type == protocol.FrameTypeEvent {
			continue // no event subscriptions exist during the handshake
		}
		if f.ID != "connect" {
			return FeatureSet{}, fmt.Errorf("connect: %w: unexpected response ID %q", ErrProtocol, f.ID)
		}
		if !*f.OK {
			return FeatureSet{}, f.gatewayError("connect")
		}
		var hello struct {
			Type     string
			Protocol int
			Server   protocol.ServerInfo
			Features *FeatureSet
			Auth     *protocol.HelloAuth
		}
		if json.Unmarshal(f.Payload, &hello) != nil || hello.Type != "hello-ok" || hello.Server.ConnID == "" ||
			hello.Features == nil || hello.Protocol < opts.MinProtocol || hello.Protocol > opts.MaxProtocol {
			return FeatureSet{}, fmt.Errorf("connect: %w: invalid hello-ok", ErrProtocol)
		}
		features := *hello.Features
		features.Protocol, features.Role, features.Scopes = hello.Protocol, "", nil
		features.ServerVersion = hello.Server.Version
		if hello.Auth != nil {
			features.Role, features.Scopes = hello.Auth.Role, hello.Auth.Scopes
		}
		if params.Auth.BootstrapToken != nil {
			if hello.Auth == nil || hello.Auth.DeviceToken == "" {
				return FeatureSet{}, fmt.Errorf("connect: %w: bootstrap response missing device token", ErrProtocol)
			}
			if err := opts.StoreDeviceToken(ctx, hello.Auth.DeviceToken); err != nil {
				return FeatureSet{}, fmt.Errorf("connect: could not store issued device token")
			}
		}
		return features, nil
	}
}

func connectParams(ctx context.Context, opts Options, nonce string) (protocol.ConnectParams, error) {
	return connectParamsWithClock(ctx, opts, nonce, time.Now)
}

func connectParamsWithClock(ctx context.Context, opts Options, nonce string, now func() time.Time) (protocol.ConnectParams, error) {
	var creds Credentials
	if opts.Credentials != nil {
		var err error
		creds, err = opts.Credentials(ctx)
		if err != nil {
			return protocol.ConnectParams{}, fmt.Errorf("connect: credentials: %w", err)
		}
	}
	p := protocol.ConnectParams{
		MinProtocol: opts.MinProtocol, MaxProtocol: opts.MaxProtocol,
		Client: protocol.ConnectClient(opts.Client), Role: opts.Role, Scopes: opts.Scopes, Caps: opts.Capabilities, Commands: opts.Commands,
		Auth: &protocol.ConnectAuth{Token: creds.Token, DeviceToken: creds.DeviceToken, Password: creds.Password, Nonce: nonce},
	}
	if creds.BootstrapToken != "" {
		if opts.DeviceSigner == nil || opts.StoreDeviceToken == nil || creds.Token != "" || creds.DeviceToken != "" || creds.Password != "" {
			return p, fmt.Errorf("connect: bootstrap requires a device signer and token storage without other credentials")
		}
		p.Auth.BootstrapToken = &creds.BootstrapToken
	}
	if s := opts.DeviceSigner; s != nil {
		key, err := s.PublicKey(ctx)
		if err != nil {
			return p, fmt.Errorf("connect: device public key: %w", err)
		}
		if len(key) != ed25519.PublicKeySize {
			return p, fmt.Errorf("connect: invalid Ed25519 device public key size")
		}
		p.Device = &protocol.ConnectDevice{
			ID: protocol.DeviceIDFromRawPublicKey(key), PublicKey: base64.RawURLEncoding.EncodeToString(key),
			SignedAt: now().UnixMilli(), Nonce: nonce,
		}
		role := strings.ToLower(strings.TrimSpace(p.Role))
		if role == "" {
			role = "operator"
		}
		sig, err := s.Sign(ctx, []byte(protocol.DeviceAuthPayloadV3(p.Device, p, role)))
		if err != nil {
			return p, fmt.Errorf("connect: sign device challenge: %w", err)
		}
		if len(sig) != ed25519.SignatureSize {
			return p, fmt.Errorf("connect: invalid Ed25519 device signature size")
		}
		p.Device.Signature = base64.RawURLEncoding.EncodeToString(sig)
	}
	return p, nil
}
