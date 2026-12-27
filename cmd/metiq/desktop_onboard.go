package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/pkg/metiqclient"
)

type desktopMarker struct{ StateDir, Identity, Revision, Binding string }

type desktopDetection struct {
	Sealed, Prepared bool
	CanActivate      bool `json:"can_activate"`
	Revision         string
	Identity         *struct {
		PublicKey string `json:"public_key"`
	}
	ProviderCheck *methods.SetupProviderCheckResult
}

func (d desktopDetection) phase() string {
	switch {
	case d.Sealed:
		return "existing"
	case d.Identity == nil:
		return "identity"
	case !d.Prepared:
		return "configuration"
	case d.CanActivate && d.Revision != "" && d.ProviderCheck != nil && d.ProviderCheck.Revision == d.Revision && d.ProviderCheck.Status == "passed":
		return "activating"
	default:
		return "verifying"
	}
}

type desktopRequest struct {
	Action         string
	Params         map[string]any
	Seed           []byte
	DeviceToken    string
	ServiceRunning bool
}

type desktopReply struct {
	Phase       string `json:"phase"`
	Endpoint    string `json:"endpoint,omitempty"`
	Binding     string `json:"binding,omitempty"`
	RecoveryKey string `json:"recoveryKey,omitempty"`
	DeviceToken string `json:"deviceToken,omitempty"`
	Code        string `json:"code,omitempty"`
}

type desktopChild struct {
	lease, frames *os.File
	done          chan struct{}
	reader        *bufio.Reader
	process       *os.Process
}

type privateFrame struct {
	Version                          int
	Type, Endpoint, SetupToken, Code string
}

func startDesktopChild(bin, bootstrap, live string, marker desktopMarker) (*desktopChild, error) {
	r, lease, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	frames, w, err := os.Pipe()
	if err != nil {
		lease.Close()
		return nil, err
	}
	defer w.Close()
	cmd := exec.Command(bin, "--bootstrap", bootstrap, "--config", live)
	cmd.Dir = filepath.Dir(bin)
	if marker.Identity != "" {
		cmd.Args = append(cmd.Args, "--desktop-resume", marker.Identity, "--desktop-resume-revision", marker.Revision)
	}
	if err = inheritDesktopPipes(cmd, r, w); err == nil {
		err = cmd.Start()
	}
	if err != nil {
		lease.Close()
		frames.Close()
		return nil, err
	}
	child := &desktopChild{lease, frames, make(chan struct{}), bufio.NewReaderSize(frames, 512), cmd.Process}
	go func() { _ = cmd.Wait(); close(child.done) }()
	return child, nil
}

func (c *desktopChild) stop() {
	c.lease.Close()
	c.frames.Close()
	// Bound grace, never infer exit from the timer. Kill only the child
	// represented by this process handle, then still wait for reaping.
	grace := time.NewTimer(10 * time.Second)
	defer grace.Stop()
	select {
	case <-c.done:
	case <-grace.C:
		_ = c.process.Kill()
		<-c.done
	}
}

func (c *desktopChild) running() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *desktopChild) receive(ctx context.Context, expected string) (privateFrame, error) {
	unregister := context.AfterFunc(ctx, func() { c.frames.Close() })
	defer unregister()
	line, err := c.reader.ReadSlice('\n')
	var f privateFrame
	if err != nil || json.Unmarshal(line, &f) != nil || f.Version != 1 {
		return privateFrame{}, errors.New("invalid handoff")
	}
	if f.Type == "failure" && f.Endpoint == "" && f.SetupToken == "" {
		return f, nil
	}
	if f.Type != expected || !metiqclient.LocalEndpoint(f.Endpoint) || (f.SetupToken != "") != (expected == "setup") || f.Code != "" {
		return privateFrame{}, errors.New("invalid handoff")
	}
	return f, nil
}

type desktopSetupConnection interface {
	setupCaller
	Close()
}

type desktopOnboard struct {
	bin, bootstrap, live, markerPath string
	child                            *desktopChild
	setup                            desktopSetupConnection
	setupToken                       string
	detected                         desktopDetection
	marker                           desktopMarker
	endpoint, phase                  string
}

func (s *desktopOnboard) closeSetup() {
	if s.setup != nil {
		s.setup.Close()
		s.setup = nil
	}
	s.setupToken = ""
}

func (s *desktopOnboard) release() {
	s.closeSetup()
	if s.child != nil {
		s.child.stop()
		s.child = nil
	}
}

func (s *desktopOnboard) detect(ctx context.Context) error {
	var d desktopDetection
	if err := setupCall(ctx, s.setup, methods.MethodSetupDetect, methods.SetupTokenRequest{SetupToken: s.setupToken}, &d); err != nil {
		return err
	}
	s.detected, s.phase = d, d.phase()
	return nil
}

func (s *desktopOnboard) configured(ctx context.Context) (bearer, endpoint string, matched, configured bool, err error) {
	raw, err := readDesktopPrivate(s.bootstrap)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, false, nil
	}
	if err != nil {
		return "", "", false, false, err
	}
	defer clear(raw)
	var boot config.BootstrapConfig
	if json.Unmarshal(raw, &boot) != nil {
		return "", "", false, false, errors.New("invalid bootstrap")
	}
	if strings.TrimSpace(boot.PrivateKey) == "" && strings.TrimSpace(boot.SignerURL) == "" {
		return "", "", false, false, nil
	}
	host, port, splitErr := net.SplitHostPort(boot.GatewayWSListenAddr)
	if splitErr == nil {
		if host == "localhost" {
			host = "127.0.0.1"
		}
		path := boot.GatewayWSPath
		if path == "" {
			path = "/ws"
		}
		endpoint = (&url.URL{Scheme: "ws", Host: net.JoinHostPort(host, port), Path: path}).String()
		if !metiqclient.LocalEndpoint(endpoint) {
			endpoint = ""
		}
	}
	if !s.marker.valid(filepath.Dir(s.bootstrap)) || !desktopActivationMatches(s.bootstrap, s.marker) {
		return "", endpoint, false, true, nil
	}
	signer, err := config.ResolveSigner(ctx, boot, nil)
	if err != nil {
		return "", "", false, true, err
	}
	pk, err := signer.GetPublicKey(ctx)
	if err != nil {
		return "", "", false, true, err
	}
	if pk.Hex() != s.marker.Identity {
		return "", endpoint, false, true, nil
	}
	return boot.GatewayWSToken, endpoint, true, true, nil
}

func (s *desktopOnboard) discover(ctx context.Context) error {
	raw, err := readDesktopPrivate(s.markerPath)
	if err == nil && json.Unmarshal(raw, &s.marker) != nil {
		return errors.New("invalid ownership marker")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, endpoint, matched, configured, err := s.configured(ctx)
	if err != nil {
		return err
	}
	if configured {
		s.endpoint, s.phase = endpoint, "existing"
		if matched {
			s.phase = "pairing"
		}
		return nil
	}
	child, err := startDesktopChild(s.bin, s.bootstrap, s.live, desktopMarker{})
	if err != nil {
		return err
	}
	s.child = child
	f, err := child.receive(ctx, "setup")
	if err != nil {
		return err
	}
	if f.Type == "failure" {
		s.release()
		if f.Code == "already_configured" {
			s.phase = "existing"
			return nil
		}
		return errors.New("startup failed")
	}
	s.setupToken = f.SetupToken
	connection, err := metiqclient.DialLocal(ctx, desktopDial(f.Endpoint, metiqclient.Credentials{Token: f.SetupToken}, nil, nil))
	if err != nil {
		return err
	}
	s.setup = &setupGatewayClient{c: connection}
	return s.detect(ctx)
}

func desktopActivationMatches(bootstrap string, marker desktopMarker) bool {
	raw, err := readDesktopPrivate(bootstrap + ".onboarding.json")
	if err != nil {
		return false
	}
	var v struct {
		Version  int
		Phase    string
		Sealed   bool
		Identity *struct {
			PublicKey string `json:"public_key"`
		}
		Prepared     *struct{ Revision string }
		Verification *struct {
			Revision      string
			Ready         bool
			ProviderCheck *methods.SetupProviderCheckResult `json:"provider_check"`
		}
	}
	err = json.Unmarshal(raw, &v)
	clear(raw)
	if err != nil || v.Version != 1 {
		return false
	}
	if v.Sealed {
		return v.Phase == "sealed"
	}
	return v.Phase == "verified" && v.Identity != nil && v.Identity.PublicKey == marker.Identity &&
		v.Prepared != nil && v.Prepared.Revision == marker.Revision && v.Verification != nil &&
		v.Verification.Ready && v.Verification.Revision == marker.Revision && v.Verification.ProviderCheck != nil &&
		v.Verification.ProviderCheck.Revision == marker.Revision && v.Verification.ProviderCheck.Status == "passed"
}

func (m desktopMarker) valid(state string) bool {
	_, err := hex.DecodeString(m.Identity)
	id := strings.ReplaceAll(m.Binding, "-", "")
	_, idErr := hex.DecodeString(id)
	return m.StateDir == state && len(m.Identity) == 64 && err == nil && m.Revision != "" && len(m.Binding) == 36 && len(id) == 32 && idErr == nil
}

func readDesktopPrivate(path string) ([]byte, error) {
	f, err := openDesktopPrivate(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		clear(data)
		return nil, errors.New("invalid private file")
	}
	return data, nil
}

func writeDesktopMarker(path string, marker desktopMarker) error {
	if err := prepareDesktopMarker(path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".activation-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(marker)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func desktopBinding() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func (s *desktopOnboard) activate(ctx context.Context) error {
	if err := s.detect(ctx); err != nil || s.phase != "activating" {
		return errors.New("activation not verified")
	}
	id := s.detected.Identity.PublicKey
	state := filepath.Dir(s.bootstrap)
	if !s.marker.valid(state) || s.marker.Identity != id || s.marker.Revision != s.detected.Revision {
		nonce, err := desktopBinding()
		if err != nil {
			return err
		}
		s.marker = desktopMarker{state, id, s.detected.Revision, nonce}
	}
	if !s.marker.valid(state) {
		return errors.New("bad activation marker")
	}
	if err := writeDesktopMarker(s.markerPath, s.marker); err != nil {
		return err
	}
	var ack struct {
		Activated, Sealed bool
		PublicKey         string `json:"public_key"`
	}
	if err := setupCall(ctx, s.setup, methods.MethodSetupActivate, methods.SetupTokenRequest{SetupToken: s.setupToken}, &ack); err != nil || !ack.Activated || !ack.Sealed || ack.PublicKey != id {
		return errors.New("activation not confirmed")
	}
	s.closeSetup()
	s.phase = "pairing"
	_, s.endpoint, _, _, _ = s.configured(ctx)
	f, err := s.child.receive(ctx, "gateway")
	if err != nil || f.Type != "gateway" {
		s.release()
		return errors.New("gateway unavailable after activation")
	}
	s.endpoint = f.Endpoint
	return nil
}

type desktopSigner ed25519.PrivateKey

func (s desktopSigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	return ed25519.PrivateKey(s).Public().(ed25519.PublicKey), nil
}
func (s desktopSigner) Sign(_ context.Context, p []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.PrivateKey(s), p), nil
}

var desktopScopes = []string{"operator.read", "operator.write", "operator.approvals"}

func desktopDial(endpoint string, v metiqclient.Credentials, signer metiqclient.DeviceSigner, scopes []string) metiqclient.Options {
	return metiqclient.Options{Endpoint: endpoint, Client: metiqclient.ClientMetadata{ID: "cli", Mode: "cli", Version: version, Platform: runtime.GOOS}, Role: "operator", Scopes: scopes, DeviceSigner: signer, Credentials: func(context.Context) (metiqclient.Credentials, error) { return v, nil }}
}

func desktopIssuePair(ctx context.Context, endpoint, bearer string, signer desktopSigner, child *desktopChild) (string, error) {
	options := desktopDial(endpoint, metiqclient.Credentials{Token: bearer}, signer, append(append([]string{}, desktopScopes...), "operator.admin"))
	options.Credentials = func(context.Context) (metiqclient.Credentials, error) {
		if !child.running() {
			return metiqclient.Credentials{}, errors.New("owned gateway exited")
		}
		return metiqclient.Credentials{Token: bearer}, nil
	}
	issuer, err := metiqclient.DialLocal(ctx, options)
	if err != nil {
		return "", err
	}
	defer issuer.Close()
	var code struct {
		Code        string
		ExpiresAtMs int64
	}
	if err = setupCall(ctx, &setupGatewayClient{c: issuer}, methods.MethodDevicePairCode, map[string]any{"scopes": desktopScopes}, &code); err != nil || code.Code == "" || code.ExpiresAtMs <= time.Now().UnixMilli() {
		return "", errors.New("pairing code unavailable")
	}
	return code.Code, nil
}

func (s *desktopOnboard) recoverGateway(ctx context.Context) (string, error) {
	if s.child != nil {
		return "", errors.New("gateway already owned")
	}
	child, err := startDesktopChild(s.bin, s.bootstrap, s.live, s.marker)
	if err != nil {
		return "", err
	}
	s.child = child
	frame, err := child.receive(ctx, "gateway")
	if err != nil || frame.Type != "gateway" {
		s.release()
		return "", errors.New("sealed gateway unavailable")
	}
	s.endpoint = frame.Endpoint
	return frame.Endpoint, nil
}

func (s *desktopOnboard) pair(ctx context.Context, r desktopRequest) (string, error) {
	if (s.phase != "pairing" && s.phase != "service" && s.phase != "ready") || len(r.Seed) != ed25519.SeedSize {
		return "", errors.New("pairing unavailable")
	}
	bearer, endpoint, owned, _, err := s.configured(ctx)
	if err != nil || !owned || endpoint == "" {
		return "", errors.New("ownership not confirmed")
	}
	if s.child != nil && s.endpoint != "" && r.Action != "authenticate" {
		endpoint = s.endpoint
	}
	s.endpoint = endpoint
	signer := desktopSigner(ed25519.NewKeyFromSeed(r.Seed))
	defer clear(signer)
	if r.DeviceToken != "" {
		owned := s.child.running()
		if r.Action == "authenticate" && (!r.ServiceRunning || owned) {
			return "", errors.New("service handoff not confirmed")
		}
		if r.Action != "authenticate" && !owned && !r.ServiceRunning {
			s.release()
			endpoint, err = s.recoverGateway(ctx)
			if err != nil {
				return "", err
			}
			owned = true
		}
		options := desktopDial(endpoint, metiqclient.Credentials{DeviceToken: r.DeviceToken}, signer, nil)
		if owned {
			child := s.child
			options.Credentials = func(context.Context) (metiqclient.Credentials, error) {
				if !child.running() {
					return metiqclient.Credentials{}, errors.New("owned gateway exited")
				}
				return metiqclient.Credentials{DeviceToken: r.DeviceToken}, nil
			}
		}
		conn, err := metiqclient.DialLocal(ctx, options)
		if err != nil && r.Action == "authenticate" {
			conn, err = desktopReconnect(ctx, options)
		}
		if err != nil {
			return "", err
		}
		conn.Close()
		s.phase = "service"
		if r.Action == "authenticate" {
			s.phase = "ready"
		}
		return "", nil
	}
	if r.Action != "pair" || bearer == "" {
		return "", errors.New("private pairing unavailable")
	}
	// Do not send the bootstrap bearer to an unknown listener occupying the
	// configured port. A private gateway frame proves this child bound it.
	if !s.child.running() {
		s.release()
		endpoint, err = s.recoverGateway(ctx)
		if err != nil {
			return "", err
		}
	}
	code, err := desktopIssuePair(ctx, endpoint, bearer, signer, s.child)
	if err != nil {
		return "", err
	}
	options := desktopDial(endpoint, metiqclient.Credentials{BootstrapToken: code}, signer, desktopScopes)
	child := s.child
	options.Credentials = func(context.Context) (metiqclient.Credentials, error) {
		if !child.running() {
			return metiqclient.Credentials{}, errors.New("owned gateway exited")
		}
		return metiqclient.Credentials{BootstrapToken: code}, nil
	}
	var token string
	options.StoreDeviceToken = func(_ context.Context, t string) error { token = t; return nil }
	conn, err := metiqclient.DialLocal(ctx, options)
	if err != nil {
		return "", err
	}
	conn.Close()
	if token == "" {
		return "", errors.New("pairing unconfirmed")
	}
	return token, nil
}

func desktopReconnect(ctx context.Context, options metiqclient.Options) (*metiqclient.Client, error) {
	for n := 0; n < 6; n++ {
		c, err := metiqclient.DialLocal(ctx, options)
		if err == nil {
			return c, nil
		}
		var netErr *net.OpError
		if n == 5 || !errors.As(err, &netErr) {
			return nil, err
		}
		timer := time.NewTimer(250 * time.Millisecond << n)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, errors.New("gateway unavailable")
}

func (s *desktopOnboard) handle(ctx context.Context, r desktopRequest) (reply desktopReply) {
	defer func() {
		clear(r.Seed)
		reply.Phase, reply.Endpoint = s.phase, s.endpoint
		if s.phase != "existing" {
			reply.Binding = s.marker.Binding
		}
	}()
	switch {
	case r.Action == "discover" && s.phase == "discovering":
		if s.discover(ctx) != nil {
			s.release()
			s.phase = "recoverableFailure"
			reply.Code = "discovery"
		}
		return
	case r.Action == "activate" && s.phase == "activating":
		if s.activate(ctx) != nil {
			// A missing activation receipt is not proof that setup is still unsealed.
			if s.phase != "pairing" {
				s.release()
				s.phase = "recoverableFailure"
			}
			reply.Code = "activation"
		}
		return
	case r.Action == "pair", r.Action == "confirm", r.Action == "authenticate":
		token, err := s.pair(ctx, r)
		if err != nil {
			reply.Code = "pairing"
		} else {
			reply.DeviceToken = token
		}
		return
	case r.Action == "release" && (s.phase == "service" || s.phase == "ready"):
		s.release()
		return
	}
	method := ""
	switch {
	case r.Action == "identity" && s.phase == "identity":
		method = methods.MethodSetupAuthStart
	case r.Action == "configure" && (s.phase == "configuration" || s.phase == "verifying" || s.phase == "activating"):
		method = methods.MethodSetupPrepareStart
	case r.Action == "verify" && s.phase == "verifying":
		method = methods.MethodSetupVerify
	}
	if method == "" || s.setup == nil {
		reply.Code = "invalid-transition"
		return
	}
	if r.Action == "verify" {
		if r.Params["consent"] != true {
			reply.Code = "consent-required"
			return
		}
		r.Params = map[string]any{"providerCheck": "live"}
	}
	if r.Params == nil {
		r.Params = map[string]any{}
	}
	r.Params["setup_token"] = s.setupToken
	var result struct {
		Nsec  string
		Ready bool
	}
	if setupCall(ctx, s.setup, method, r.Params, &result) != nil {
		reply.Code = "request-failed"
		return
	}
	reply.RecoveryKey = result.Nsec
	if s.detect(ctx) != nil {
		// The mutation may have committed. Resume from daemon state rather
		// than offering the previous phase's action again.
		s.release()
		s.phase = "recoverableFailure"
		reply.Code = "detect-failed"
		return
	}
	if r.Action == "verify" && !result.Ready {
		reply.Code = "verification-failed"
	}
	return
}

// EOF on the private app-to-helper input lease cancels an in-flight RPC.
func serveDesktopOnboard(ctx context.Context, in io.Reader, out io.Writer, s *desktopOnboard) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.release()
	requests := make(chan desktopRequest, 1)
	go func() {
		defer cancel()
		scan := bufio.NewScanner(in)
		scan.Buffer(make([]byte, 4096), 64<<10)
		for scan.Scan() {
			var req desktopRequest
			if json.Unmarshal(scan.Bytes(), &req) != nil {
				return
			}
			select {
			case requests <- req:
			case <-ctx.Done():
				return
			default:
				return
			}
		}
	}()
	enc := json.NewEncoder(out)
	for {
		select {
		case <-ctx.Done():
			return nil
		case req := <-requests:
			call, done := context.WithTimeout(ctx, 90*time.Second)
			reply := s.handle(call, req)
			done()
			if ctx.Err() != nil {
				return nil
			}
			if enc.Encode(reply) != nil {
				return errors.New("desktop connection closed")
			}
		}
	}
}

func runDesktopOnboard(args []string) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return errors.New("expected absolute metadata directory")
	}
	bootstrap, live, err := resolveOnboardPaths("", "")
	if err != nil {
		return errors.New("local setup paths unavailable")
	}
	cli, err := os.Executable()
	if err != nil {
		return errors.New("helper path unavailable")
	}
	bin := filepath.Join(filepath.Dir(cli), "metiqd")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	return serveDesktopOnboard(context.Background(), os.Stdin, os.Stdout, &desktopOnboard{bin: bin, bootstrap: bootstrap, live: live, markerPath: filepath.Join(args[0], "onboarding", "activation.json"), phase: "discovering"})
}
