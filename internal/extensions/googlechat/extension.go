// Package googlechat implements a Google Chat channel extension for metiq
// using the Google Chat REST API with service-account authentication.
//
// Inbound messages arrive via an HTTP webhook pushed by Google Chat.
// Outbound messages are sent via the Chat API using an OAuth2 access token
// minted from a service-account key.
//
// Registration: import _ "metiq/internal/extensions/googlechat" in the
// daemon main.go to include this plugin in the binary.
//
// Config schema (under nostr_channels.<name>.config):
//
//	{
//	  "service_account_json": "/path/to/sa.json",  // required: path or inline JSON
//	  "space_name":           "spaces/XXXXXX",      // required: target Chat space
//	  "webhook_path":         "/webhooks/googlechat/my-channel", // HTTP path for inbound
//	  "allowed_senders":      [],                   // optional: email allowlist
//	  "project_number":       "1234567890",        // required for inbound JWT aud check
//	  "skip_jwt_verify":      false                 // set true in tests only
//	}
//
// Webhook setup: in the Google Cloud Console, configure your Chat app to push
// events to <admin_addr><webhook_path>.
//
// To add a Google Chat channel to your metiq config:
//
//	"nostr_channels": {
//	  "gchat-main": {
//	    "kind": "googlechat",
//	    "config": {
//	      "service_account_json": "/etc/metiq/sa.json",
//	      "space_name": "spaces/AAAAAA"
//	    }
//	  }
//	}
package googlechat

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func init() {
	sdk.RegisterChannelConstructor("googlechat", func() sdk.ChannelPlugin { return &GoogleChatPlugin{} })
}

// GoogleChatPlugin is the factory for Google Chat channel instances.
type GoogleChatPlugin struct{}

func (p *GoogleChatPlugin) ID() string   { return "googlechat" }
func (p *GoogleChatPlugin) Type() string { return "Google Chat" }

func (p *GoogleChatPlugin) ConfigSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"service_account_json": map[string]any{
				"type":        "string",
				"description": "Path to service account JSON file, or the JSON content itself.",
			},
			"space_name": map[string]any{
				"type":        "string",
				"description": "Google Chat space resource name (e.g. spaces/XXXXXX).",
			},
			"webhook_path": map[string]any{
				"type":        "string",
				"description": "HTTP path the daemon should register for inbound push events.",
			},
			"allowed_senders": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional allowlist of Google account email addresses.",
			},
			"project_number": map[string]any{
				"type":        "string",
				"description": "Google Cloud project number used as the audience for inbound Google Chat JWTs.",
			},
			"skip_jwt_verify": map[string]any{
				"type":        "boolean",
				"description": "Skip inbound JWT signature verification (for testing only).",
			},
		},
		"required": []string{"service_account_json", "space_name"},
	}
}

func (p *GoogleChatPlugin) Capabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		Threads:      true,
		MultiAccount: true,
	}
}

// GatewayMethods exposes no additional gateway methods; inbound handling is
// done via the webhook registry below.
func (p *GoogleChatPlugin) GatewayMethods() []sdk.GatewayMethod { return nil }

func (p *GoogleChatPlugin) Connect(
	ctx context.Context,
	channelID string,
	cfg map[string]any,
	onMessage func(sdk.InboundChannelMessage),
) (sdk.ChannelHandle, error) {
	saRaw, _ := cfg["service_account_json"].(string)
	spaceName, _ := cfg["space_name"].(string)
	if saRaw == "" || spaceName == "" {
		return nil, fmt.Errorf("googlechat channel %q: service_account_json and space_name are required", channelID)
	}

	sa, err := loadServiceAccount(saRaw)
	if err != nil {
		return nil, fmt.Errorf("googlechat channel %q: load service account: %w", channelID, err)
	}

	allowedSenders := map[string]bool{}
	switch v := cfg["allowed_senders"].(type) {
	case []interface{}:
		for _, s := range v {
			if e, ok := s.(string); ok && e != "" {
				allowedSenders[e] = true
			}
		}
	}

	skipJWTVerify := false
	if v, ok := cfg["skip_jwt_verify"].(bool); ok {
		skipJWTVerify = v
	}
	projectNumber, _ := cfg["project_number"].(string)

	bot := &gchatBot{
		channelID:        channelID,
		spaceName:        spaceName,
		sa:               sa,
		allowedSenders:   allowedSenders,
		skipJWTVerify:    skipJWTVerify,
		projectNumber:    projectNumber,
		inboundJWKSURL:   googleChatJWKSURL,
		inboundJWKSCache: newInboundJWKSCache(),
		onMessage:        onMessage,
		seenMessages:     channels.NewSeenCache(),
		done:             make(chan struct{}),
		httpClient:       &http.Client{Timeout: 15 * time.Second},
	}

	registerWebhook(channelID, bot)
	log.Printf("googlechat: webhook handler registered for channel %s (space=%s)", channelID, spaceName)
	return bot, nil
}

// ─── Service-account helpers ──────────────────────────────────────────────────

type serviceAccount struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

func loadServiceAccount(raw string) (*serviceAccount, error) {
	var data []byte
	// Detect inline JSON vs file path.
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		var err error
		data, err = os.ReadFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("read service account file %q: %w", trimmed, err)
		}
	}
	var sa serviceAccount
	if err := json.Unmarshal(data, &sa); err != nil {
		return nil, fmt.Errorf("parse service account JSON: %w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return nil, fmt.Errorf("service account JSON missing client_email or private_key")
	}
	if sa.TokenURI == "" {
		sa.TokenURI = "https://oauth2.googleapis.com/token"
	}
	return &sa, nil
}

// mintJWT creates a signed JWT for the service-account OAuth2 flow.
func mintJWT(sa *serviceAccount, scope string, now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))

	exp := now.Add(time.Hour).Unix()
	payload, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": scope,
		"aud":   sa.TokenURI,
		"exp":   exp,
		"iat":   now.Unix(),
	})
	encodedPayload := base64.RawURLEncoding.EncodeToString(payload)

	signingInput := header + "." + encodedPayload
	h := sha256.New()
	h.Write([]byte(signingInput))
	digest := h.Sum(nil)

	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil {
		return "", fmt.Errorf("service account: failed to decode PEM private key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Try PKCS1.
		pk, e2 := x509.ParsePKCS1PrivateKey(block.Bytes)
		if e2 != nil {
			return "", fmt.Errorf("service account: parse private key: %w (PKCS8: %v)", e2, err)
		}
		key = pk
	}

	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return "", fmt.Errorf("service account: private key is not RSA")
	}

	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest)
	if err != nil {
		return "", fmt.Errorf("service account: sign JWT: %w", err)
	}

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ─── Global webhook registry ──────────────────────────────────────────────────

var (
	webhookMu       sync.RWMutex
	webhookHandlers = map[string]*gchatBot{}
)

func registerWebhook(channelID string, bot *gchatBot) {
	webhookMu.Lock()
	webhookHandlers[channelID] = bot
	webhookMu.Unlock()
}

// HandleWebhook dispatches an incoming Google Chat push event to the registered
// bot for channelID.  Call this from the admin HTTP server.
func HandleWebhook(channelID string, w http.ResponseWriter, r *http.Request) {
	webhookMu.RLock()
	bot, ok := webhookHandlers[channelID]
	webhookMu.RUnlock()
	if !ok {
		http.Error(w, "unknown channel", http.StatusNotFound)
		return
	}
	bot.handlePush(w, r)
}

// ─── Bot implementation ───────────────────────────────────────────────────────

type gchatBot struct {
	seenMessages     *channels.SeenCache
	channelID        string
	spaceName        string
	sa               *serviceAccount
	allowedSenders   map[string]bool
	skipJWTVerify    bool
	projectNumber    string
	inboundJWKSURL   string
	inboundJWKSCache *inboundJWKSCache
	onMessage        func(sdk.InboundChannelMessage)
	done             chan struct{}
	httpClient       *http.Client
	// token cache
	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

func (b *gchatBot) ID() string { return b.channelID }

func (b *gchatBot) Close() {
	select {
	case <-b.done:
	default:
		close(b.done)
	}
	webhookMu.Lock()
	delete(webhookHandlers, b.channelID)
	webhookMu.Unlock()
}

// ─── Inbound JWT verification ─────────────────────────────────────────────────

const (
	googleChatJWTIssuer = "chat@system.gserviceaccount.com"
	googleChatJWKSURL   = "https://www.googleapis.com/service_accounts/v1/jwk/chat@system.gserviceaccount.com"
	inboundJWKSCacheTTL = time.Hour
)

type inboundJWKSCache struct {
	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	expires time.Time
}

func newInboundJWKSCache() *inboundJWKSCache {
	return &inboundJWKSCache{keys: map[string]*rsa.PublicKey{}}
}

type inboundJWTHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

type inboundJWTClaims struct {
	Iss string `json:"iss"`
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
}

// verifyInboundJWT verifies Google Chat's project-number self-signed JWT. The
// token must be RS256-signed by chat@system.gserviceaccount.com, target the
// configured Google Cloud project number as aud, and be unexpired.
func (b *gchatBot) verifyInboundJWT(r *http.Request) bool {
	if b.skipJWTVerify {
		return true
	}
	if b.projectNumber == "" {
		log.Printf("googlechat: inbound JWT verification failed: project_number is not configured")
		return false
	}
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	return b.verifyInboundJWTToken(r.Context(), strings.TrimPrefix(authHeader, "Bearer "))
}

func (b *gchatBot) verifyInboundJWTToken(ctx context.Context, token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return false
	}

	var header inboundJWTHeader
	if !decodeJWTSegment(parts[0], &header) {
		return false
	}
	if header.Alg != "RS256" || header.Kid == "" {
		return false
	}

	var claims inboundJWTClaims
	if !decodeJWTSegment(parts[1], &claims) {
		return false
	}
	if claims.Iss != googleChatJWTIssuer || claims.Aud != b.projectNumber {
		return false
	}
	now := time.Now().Unix()
	if claims.Exp == 0 || now > claims.Exp {
		return false
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return false
	}

	key, err := b.inboundJWKSCacheOrDefault().publicKey(ctx, b.httpClientOrDefault(), b.inboundJWKSURLOrDefault(), header.Kid, false)
	if err != nil {
		return false
	}
	if verifyRS256JWT(parts[0]+"."+parts[1], sig, key) {
		return true
	}

	// If verification failed, refresh once in case Google rotated the key while
	// this process still had a stale cached key with the same kid.
	key, err = b.inboundJWKSCacheOrDefault().publicKey(ctx, b.httpClientOrDefault(), b.inboundJWKSURLOrDefault(), header.Kid, true)
	if err != nil {
		return false
	}
	return verifyRS256JWT(parts[0]+"."+parts[1], sig, key)
}

func decodeJWTSegment(segment string, out any) bool {
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

func verifyRS256JWT(signingInput string, sig []byte, key *rsa.PublicKey) bool {
	digest := sha256.Sum256([]byte(signingInput))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) == nil
}

func (b *gchatBot) inboundJWKSCacheOrDefault() *inboundJWKSCache {
	if b.inboundJWKSCache == nil {
		b.inboundJWKSCache = newInboundJWKSCache()
	}
	return b.inboundJWKSCache
}

func (b *gchatBot) inboundJWKSURLOrDefault() string {
	if b.inboundJWKSURL != "" {
		return b.inboundJWKSURL
	}
	return googleChatJWKSURL
}

func (b *gchatBot) httpClientOrDefault() *http.Client {
	if b.httpClient != nil {
		return b.httpClient
	}
	return http.DefaultClient
}

func (c *inboundJWKSCache) publicKey(ctx context.Context, client *http.Client, url, kid string, forceRefresh bool) (*rsa.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !forceRefresh && time.Now().Before(c.expires) {
		if key := c.keys[kid]; key != nil {
			return key, nil
		}
	}

	keys, ttl, err := fetchInboundJWKS(ctx, client, url)
	if err != nil {
		return nil, err
	}
	c.keys = keys
	c.expires = time.Now().Add(ttl)
	if key := c.keys[kid]; key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("googlechat: jwks kid %q not found", kid)
}

func fetchInboundJWKS(ctx context.Context, client *http.Client, url string) (map[string]*rsa.PublicKey, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fetch google chat jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("fetch google chat jwks: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("read google chat jwks: %w", err)
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &jwks); err != nil {
		return nil, 0, fmt.Errorf("parse google chat jwks: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, jwk := range jwks.Keys {
		if jwk.Kty != "RSA" || jwk.Kid == "" || jwk.N == "" || jwk.E == "" {
			continue
		}
		if jwk.Use != "" && jwk.Use != "sig" {
			continue
		}
		if jwk.Alg != "" && jwk.Alg != "RS256" {
			continue
		}
		key, err := rsaPublicKeyFromJWK(jwk.N, jwk.E)
		if err != nil {
			continue
		}
		keys[jwk.Kid] = key
	}
	if len(keys) == 0 {
		return nil, 0, fmt.Errorf("google chat jwks contained no usable RSA keys")
	}
	return keys, jwksTTL(resp.Header), nil
}

func rsaPublicKeyFromJWK(nRaw, eRaw string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nRaw)
	if err != nil {
		return nil, err
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eRaw)
	if err != nil {
		return nil, err
	}
	e := new(big.Int).SetBytes(eBytes)
	if !e.IsInt64() || e.Sign() <= 0 {
		return nil, fmt.Errorf("invalid RSA exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: int(e.Int64())}, nil
}

func jwksTTL(h http.Header) time.Duration {
	for _, directive := range strings.Split(h.Get("Cache-Control"), ",") {
		directive = strings.TrimSpace(strings.ToLower(directive))
		if strings.HasPrefix(directive, "max-age=") {
			seconds, err := strconv.Atoi(strings.TrimPrefix(directive, "max-age="))
			if err == nil && seconds > 0 {
				return time.Duration(seconds) * time.Second
			}
		}
	}
	return inboundJWKSCacheTTL
}

// ─── Push handler ─────────────────────────────────────────────────────────────

type gchatPushEvent struct {
	Type      string `json:"type"`
	EventTime string `json:"eventTime"`
	Message   *struct {
		Name   string `json:"name"`
		Sender struct {
			Name        string `json:"name"`
			DisplayName string `json:"displayName"`
			Email       string `json:"email"`
		} `json:"sender"`
		Text   string `json:"text"`
		Thread *struct {
			Name string `json:"name"`
		} `json:"thread"`
	} `json:"message"`
	Space *struct {
		Name string `json:"name"`
	} `json:"space"`
}

func (b *gchatBot) handlePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !b.verifyInboundJWT(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}

	var ev gchatPushEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, "parse event", http.StatusBadRequest)
		return
	}

	if ev.Type != "MESSAGE" || ev.Message == nil {
		w.WriteHeader(http.StatusOK)
		return
	}

	if len(b.allowedSenders) > 0 && !b.allowedSenders[ev.Message.Sender.Email] {
		w.WriteHeader(http.StatusOK)
		return
	}

	text := strings.TrimSpace(ev.Message.Text)
	if text == "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	senderID := ev.Message.Sender.Email
	if senderID == "" {
		senderID = ev.Message.Sender.Name
	}

	if ev.Message.Name != "" && b.seenMessages != nil && b.seenMessages.Add(ev.Message.Name) {
		w.WriteHeader(http.StatusOK)
		return
	}

	var threadID string
	if ev.Message.Thread != nil {
		threadID = ev.Message.Thread.Name
	}
	b.onMessage(sdk.InboundChannelMessage{
		ThreadID:  threadID,
		ChannelID: b.channelID,
		SenderID:  senderID,
		Text:      text,
		EventID:   ev.Message.Name,
	})

	// Respond with an empty JSON object (required by Google Chat).
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("{}"))
}

// ─── OAuth2 token management ──────────────────────────────────────────────────

const chatScope = "https://www.googleapis.com/auth/chat.bot"

func (b *gchatBot) accessToken(ctx context.Context) (string, error) {
	b.tokenMu.Lock()
	defer b.tokenMu.Unlock()
	if b.cachedToken != "" && time.Now().Before(b.tokenExpiry.Add(-30*time.Second)) {
		return b.cachedToken, nil
	}

	jwt, err := mintJWT(b.sa, chatScope, time.Now())
	if err != nil {
		return "", err
	}

	body := "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=" + jwt
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.sa.TokenURI,
		strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch access token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("parse token response: %w", err)
	}
	if result.AccessToken == "" {
		return "", fmt.Errorf("token error: %s: %s", result.Error, result.ErrorDesc)
	}
	b.cachedToken = result.AccessToken
	if result.ExpiresIn > 0 {
		b.tokenExpiry = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	} else {
		b.tokenExpiry = time.Now().Add(time.Hour)
	}
	return b.cachedToken, nil
}

func (b *gchatBot) doAPI(ctx context.Context, method, path string, reqBody any) ([]byte, error) {
	token, err := b.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		data, _ := json.Marshal(reqBody)
		bodyReader = bytes.NewReader(data)
	}
	apiURL := "https://chat.googleapis.com/v1/" + strings.TrimPrefix(path, "/")
	req, err := http.NewRequestWithContext(ctx, method, apiURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &apiErr)
		if apiErr.Error.Message != "" {
			return nil, fmt.Errorf("googlechat API %s %s: status %d: %s", method, path, resp.StatusCode, apiErr.Error.Message)
		}
		return nil, fmt.Errorf("googlechat API %s %s: status %d", method, path, resp.StatusCode)
	}
	return raw, nil
}

// ─── Send ─────────────────────────────────────────────────────────────────────

func (b *gchatBot) Send(ctx context.Context, text string) error {
	path := b.spaceName + "/messages"
	_, err := b.doAPI(ctx, http.MethodPost, path, map[string]any{"text": text})
	return err
}

// ─── ThreadHandle ─────────────────────────────────────────────────────────────

// SendInThread posts a reply in a Google Chat thread.
// threadID is the thread resource name (e.g. spaces/XXX/threads/YYY).
func (b *gchatBot) SendInThread(ctx context.Context, threadID, text string) error {
	path := b.spaceName + "/messages?messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"
	_, err := b.doAPI(ctx, http.MethodPost, path, map[string]any{
		"text":   text,
		"thread": map[string]string{"name": threadID},
	})
	return err
}
