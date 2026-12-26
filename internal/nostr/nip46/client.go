package nip46

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"metiq/internal/nostr/nipae"
	"metiq/internal/nostr/nostrhex"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip44"
)

// RPCError is an authenticated error returned by the remote signer.
type RPCError struct {
	Method  string
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("NIP-46 %s: %s", e.Method, e.Message)
}

// switch_relays is optional in NIP-46 and signers word their rejection
// differently ("unsupported method", "unsupported_method"), so any signer
// error for it keeps the current relays. Transport errors still fail.
func signerDeclined(err error, method string) bool {
	var remoteErr *RPCError
	return errors.As(err, &remoteErr) && remoteErr.Method == method
}

type ClientOptions struct {
	ClientKey    nostr.SecretKey
	RemoteSigner nostr.PubKey
	// VerifiedUser restores the previously authenticated user key of a persisted session.
	VerifiedUser nostr.PubKey
	Relays       []string
	Transport    Transport
	OnAuth       func(string)
	OnClosed     func(error)
}

// Client is a NIP-46 client and a nostr.Keyer. The client key only authenticates
// the NIP-46 channel; all user identity operations stay in the remote signer.
type Client struct {
	mu              sync.RWMutex
	clientKey       nostr.SecretKey
	clientPub       nostr.PubKey
	remoteSigner    nostr.PubKey
	userPub         nostr.PubKey
	relays          []string
	transport       Transport
	conversationKey [32]byte
	onAuth          func(string)
	onClosed        func(error)
	ctx             context.Context
	cancel          context.CancelFunc
	subCancel       context.CancelFunc
	subReady        <-chan struct{}
	subDone         <-chan struct{}
	pending         map[string]chan Response
	seen            map[nostr.ID]struct{}
	seenOrder       []nostr.ID
	now             func() time.Time
	recovery        *RequestRecovery
}

var _ nostr.Keyer = (*Client)(nil)

func NewClient(parent context.Context, opts ClientOptions) (*Client, error) {
	if parent == nil {
		parent = context.Background()
	}
	if opts.RemoteSigner == nostr.ZeroPK {
		return nil, fmt.Errorf("NIP-46 remote-signer pubkey is required")
	}
	relays, err := normalizeRelayURLs(opts.Relays)
	if err != nil || len(relays) == 0 {
		if err == nil {
			err = fmt.Errorf("NIP-46 requires at least one relay")
		}
		return nil, err
	}
	conversation, err := nip44.GenerateConversationKey(opts.RemoteSigner, opts.ClientKey)
	if err != nil {
		return nil, fmt.Errorf("derive NIP-46 conversation key: %w", err)
	}
	if opts.Transport == nil {
		opts.Transport = NewPoolTransport(nil, opts.ClientKey)
	}
	ctx, cancel := context.WithCancel(parent)
	c := &Client{
		clientKey: opts.ClientKey, clientPub: opts.ClientKey.Public(), remoteSigner: opts.RemoteSigner, userPub: opts.VerifiedUser,
		relays: relays, transport: opts.Transport, conversationKey: conversation,
		onAuth: opts.OnAuth, onClosed: opts.OnClosed, ctx: ctx, cancel: cancel,
		pending: map[string]chan Response{}, seen: map[nostr.ID]struct{}{}, now: time.Now,
	}
	if err := c.replaceSubscription(relays); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func ConnectBunker(ctx context.Context, clientKey nostr.SecretKey, rawURL string, transport Transport, permissions PermissionSet, metadata ClientMetadata, onAuth func(string)) (*Client, error) {
	token, err := ParseBunkerURL(rawURL)
	if err != nil {
		return nil, err
	}
	// ctx bounds the connection handshake only. The returned signer is a
	// long-lived runtime dependency and must remain usable after a caller
	// releases a startup timeout. Client.Close owns its lifetime explicitly.
	client, err := NewClient(context.WithoutCancel(ctx), ClientOptions{ClientKey: clientKey, RemoteSigner: token.RemoteSigner, Relays: token.Relays, Transport: transport, OnAuth: onAuth})
	if err != nil {
		return nil, err
	}
	metadataJSON := ""
	if metadata != (ClientMetadata{}) {
		metadataJSON, err = encodeJSON(metadata)
		if err != nil {
			client.Close()
			return nil, err
		}
	}
	result, err := client.RPC(ctx, MethodConnect, []string{token.RemoteSigner.Hex(), token.Secret, permissions.String(), metadataJSON})
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("NIP-46 connect: %w", err)
	}
	if result != "ack" && result != token.Secret {
		client.Close()
		return nil, fmt.Errorf("NIP-46 connect returned invalid acknowledgement")
	}
	if _, err := client.GetPublicKey(ctx); err != nil {
		client.Close()
		return nil, err
	}
	if _, err := client.SwitchRelays(ctx); err != nil && !signerDeclined(err, MethodSwitchRelays) {
		client.Close()
		return nil, err
	}
	return client, nil
}

// AcceptNostrConnect waits on the client-created token for a signer response.
// Completion is driven by an authenticated EVENT; the caller controls lifetime
// solely through ctx.
func AcceptNostrConnect(ctx context.Context, clientKey nostr.SecretKey, rawURL string, transport Transport, onAuth func(string)) (*Client, error) {
	return AcceptNostrConnectReady(ctx, clientKey, rawURL, transport, onAuth, nil)
}

// AcceptNostrConnectReady announces when an invitation can safely be shown.
// See Subscription.Ready for transport readiness semantics.
func AcceptNostrConnectReady(ctx context.Context, clientKey nostr.SecretKey, rawURL string, transport Transport, onAuth func(string), onReady func()) (*Client, error) {
	token, err := ParseNostrConnectURL(rawURL)
	if err != nil {
		return nil, err
	}
	if token.ClientPubKey != clientKey.Public() {
		return nil, fmt.Errorf("nostrconnect client pubkey does not match client key")
	}
	handedOff := false
	if transport == nil {
		owned := NewPoolTransport(nil, clientKey)
		transport = owned
		defer func() {
			if !handedOff {
				owned.Pool.Close("NIP-46 invitation ended")
			}
		}()
	}
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sub := transport.Subscribe(subCtx, token.Relays, nostr.Filter{Kinds: []nostr.Kind{Kind}, Tags: nostr.TagMap{"p": []string{token.ClientPubKey.Hex()}}, LimitZero: true})
	for {
		select {
		case _, ok := <-sub.Ready:
			if ok && onReady != nil {
				onReady()
				onReady = nil
			}
			sub.Ready = nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case err, ok := <-sub.Closed:
			if !ok {
				sub.Closed = nil
			} else if err != nil {
				log.Printf("NIP-46 invitation subscription closed: %v", err)
			}

		case event, ok := <-sub.Events:
			if !ok {
				return nil, fmt.Errorf("NIP-46 nostrconnect subscription ended before connection")
			}
			if err := validateProtocolEvent(event, nostr.ZeroPK, token.ClientPubKey, time.Now()); err != nil {
				continue
			}
			conversation, err := nip44.GenerateConversationKey(event.PubKey, clientKey)
			if err != nil {
				continue
			}
			plain, err := nip44.Decrypt(event.Content, conversation)
			if err != nil {
				continue
			}
			var response Response
			if json.Unmarshal([]byte(plain), &response) != nil || response.Error != "" || response.Result != token.Secret {
				continue
			}
			if onReady != nil {
				onReady()
				onReady = nil
			}
			// The invitation context bounds acceptance, not the lifetime of the
			// returned signer. Client.Close owns the long-lived subscription.
			client, err := NewClient(context.WithoutCancel(ctx), ClientOptions{ClientKey: clientKey, RemoteSigner: event.PubKey, Relays: token.Relays, Transport: transport, OnAuth: onAuth})
			if err != nil {
				return nil, err
			}
			if _, err := client.GetPublicKey(ctx); err != nil {
				client.Close()
				return nil, err
			}
			if _, err := client.SwitchRelays(ctx); err != nil && !signerDeclined(err, MethodSwitchRelays) {
				client.Close()
				return nil, err
			}
			handedOff = true
			return client, nil
		}
	}
}

func (c *Client) replaceSubscription(relays []string) error {
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return c.ctx.Err()
	}
	subCtx, subCancel := context.WithCancel(c.ctx)
	log.Printf("NIP-46 listening for signer %s replies on %v", c.remoteSigner.Hex(), relays)
	// NIP-46 replies are ephemeral. Reopen live and let request correlation
	// and timestamp validation reject stale replies, not the relay's since
	// filter (which would also drop a valid response from a slower clock).
	filter := nostr.Filter{Kinds: []nostr.Kind{Kind}, Authors: []nostr.PubKey{c.remoteSigner}, Tags: nostr.TagMap{"p": []string{c.clientPub.Hex()}}, LimitZero: true}
	sub := c.transport.Subscribe(subCtx, relays, filter)
	oldCancel := c.subCancel
	ready := make(chan struct{})
	if sub.Ready == nil {
		close(ready)
	}
	done := make(chan struct{})
	c.subReady, c.subDone = ready, done
	c.subCancel = subCancel
	c.relays = append([]string(nil), relays...)
	c.mu.Unlock()
	go func() { defer close(done); c.consume(subCtx, sub, ready) }()
	if oldCancel != nil {
		oldCancel()
	}
	return nil
}

func (c *Client) consume(ctx context.Context, sub Subscription, ready chan struct{}) {
	readyClosed := sub.Ready == nil
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-sub.Ready:
			if !ok {
				sub.Ready = nil
				continue
			}
			if !readyClosed {
				close(ready)
				readyClosed = true
			}
			c.mu.RLock()
			r := c.recovery
			c.mu.RUnlock()
			if r != nil && ctx.Err() == nil {
				r.reconnected()
			}
		case err, ok := <-sub.Closed:
			if !ok {
				sub.Closed = nil
				continue
			}
			if err != nil {
				log.Printf("NIP-46 reply subscription closed: %v", err)
				if c.onClosed != nil {
					c.onClosed(err)
				}
			}
		case event, ok := <-sub.Events:
			if !ok {
				return
			}
			c.handleResponse(event)
		}
	}
}

func (c *Client) handleResponse(event nostr.Event) {
	// Every drop is logged: a silently ignored reply leaves the caller waiting.
	if err := validateProtocolEvent(event, c.remoteSigner, c.clientPub, c.now()); err != nil {
		log.Printf("NIP-46 dropped event %s from %s: %v", event.ID.Hex(), event.PubKey.Hex(), err)
		return
	}
	c.mu.Lock()
	if _, ok := c.seen[event.ID]; ok {
		c.mu.Unlock()
		return
	}
	c.seen[event.ID] = struct{}{}
	c.seenOrder = append(c.seenOrder, event.ID)
	if len(c.seenOrder) > 2048 {
		delete(c.seen, c.seenOrder[0])
		c.seenOrder = c.seenOrder[1:]
	}
	c.mu.Unlock()
	plain, err := nip44.Decrypt(event.Content, c.conversationKey)
	if err != nil {
		log.Printf("NIP-46 dropped event %s: NIP-44 decrypt failed: %v", event.ID.Hex(), err)
		return
	}
	var response Response
	if json.Unmarshal([]byte(plain), &response) != nil || response.ID == "" {
		log.Printf("NIP-46 dropped event %s: reply is not a NIP-46 response", event.ID.Hex())
		return
	}
	c.mu.RLock()
	ch := c.pending[response.ID]
	c.mu.RUnlock()
	if ch == nil {
		log.Printf("NIP-46 dropped event %s: no pending request %s", event.ID.Hex(), response.ID)
		return
	}
	log.Printf("NIP-46 reply to request %s received in event %s", response.ID, event.ID.Hex())
	if response.Result == "auth_url" && response.Error != "" {
		if c.onAuth != nil {
			c.onAuth(response.Error)
		}
		return // keep the same correlation listener for the post-auth response
	}
	select {
	case ch <- response:
	default:
	}
}

func validateProtocolEvent(event nostr.Event, author, recipient nostr.PubKey, now time.Time) error {
	if event.Kind != Kind {
		return fmt.Errorf("unexpected NIP-46 kind %d", event.Kind)
	}
	if author != nostr.ZeroPK && event.PubKey != author {
		return fmt.Errorf("unexpected NIP-46 author")
	}
	if !hasPTag(event.Tags, recipient.Hex()) {
		return fmt.Errorf("missing NIP-46 recipient p tag")
	}
	if !event.CheckID() || !event.VerifySignature() {
		return fmt.Errorf("invalid NIP-46 event signature")
	}
	delta := now.Unix() - int64(event.CreatedAt)
	if delta < -600 || delta > 600 {
		return fmt.Errorf("NIP-46 event timestamp outside 10 minute window")
	}
	return nil
}

func hasPTag(tags nostr.Tags, pubkey string) bool {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == "p" && tag[1] == pubkey {
			return true
		}
	}
	return false
}

// rateLimitRetryDelay is the first backoff after a signer rate-limit reply;
// it doubles on each further attempt. A variable so tests need not wait.
var rateLimitRetryDelay = 250 * time.Millisecond

const rateLimitRetries = 4

// signerRateLimited reports whether the signer explicitly refused the request
// as rate limited (Grotto: org.nostr.Signer.Error.RateLimited or rate_limited).
func signerRateLimited(err error) bool {
	var remoteErr *RPCError
	if !errors.As(err, &remoteErr) {
		return false
	}
	msg := strings.ToLower(remoteErr.Message)
	return strings.Contains(msg, "ratelimited") || strings.Contains(msg, "rate_limited") || strings.Contains(msg, "rate limited")
}

// RPC sends one request and waits for its reply. A rate-limit refusal is an
// explicit signer response, so the request is re-sent (with a fresh id) after
// an exponential backoff, a bounded number of times.
func (c *Client) RPC(ctx context.Context, method string, params []string) (string, error) {
	delay := rateLimitRetryDelay
	for attempt := 0; ; attempt++ {
		result, err := c.rpcOnce(ctx, method, params)
		if err == nil || attempt == rateLimitRetries || !signerRateLimited(err) {
			return result, err
		}
		log.Printf("NIP-46 signer rate-limited %s; retrying in %s", method, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", err
		case <-timer.C:
		}
		delay *= 2
	}
}

func (c *Client) rpcOnce(ctx context.Context, method string, params []string) (string, error) {
	if !knownMethod(method) {
		return "", fmt.Errorf("unsupported NIP-46 method %q", method)
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", fmt.Errorf("generate NIP-46 request id: %w", err)
	}
	id := hex.EncodeToString(idBytes)
	// NIP-46 params is always an array of strings. A nil slice would encode
	// as null, which strict signers (Grotto) cannot parse and drop unanswered.
	if params == nil {
		params = []string{}
	}
	payload, err := encodeJSON(Request{ID: id, Method: method, Params: params})
	if err != nil {
		return "", err
	}
	if len(payload) > MaxRequestBytes {
		return "", nipae.ErrPlaintextTooLarge
	}
	r, _ := ctx.Value(requestRecoveryKey{}).(*RequestRecovery)
	c.mu.RLock()
	gate := c.recovery
	c.mu.RUnlock()
	if r != nil && r != gate {
		return "", errors.New("NIP-46 retry belongs to a different session")
	}
	if r != nil {
		if err := r.acquire(ctx, c.ctx); err != nil {
			return "", err
		}
		defer r.release()
	}
	responses := make(chan Response, 1)
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return "", c.ctx.Err()
	}
	c.pending[id] = responses
	clientKey, ready, done := c.clientKey, c.subReady, c.subDone
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer func() { stop(); cancel() }()
	if r == nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-done:
			return "", errors.New("NIP-46 response subscription ended")
		case <-ready:
		}
	}
	publish := func() error {
		if r != nil {
			c.mu.RLock()
			ready, done := c.subReady, c.subDone
			c.mu.RUnlock()
			select {
			case <-done:
				if err := c.replaceSubscription(c.Relays()); err != nil {
					return err
				}
				return errors.New("NIP-46 response subscription reopening")
			default:
			}
			select {
			case <-ready:
			default:
				return errors.New("NIP-46 response subscription not ready")
			}
		}
		content, err := nip44.Encrypt(payload, c.conversationKey)
		if err != nil {
			return fmt.Errorf("encrypt NIP-46 request: %w", err)
		}
		event := nostr.Event{Kind: Kind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", c.remoteSigner.Hex()}}, Content: content}
		if err := event.Sign(clientKey); err != nil {
			return fmt.Errorf("sign NIP-46 request: %w", err)
		}
		return c.transport.Publish(ctx, c.Relays(), event)
	}
	var response Response
	if r != nil {
		response, err = r.wait(ctx, publish, responses)
	} else if err = publish(); err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case response = <-responses:
			if gate != nil {
				gate.received()
				gate.Resend()
			}
		}
	}
	if err != nil {
		return "", err
	}
	if response.Error != "" {
		return "", &RPCError{Method: method, Message: response.Error}
	}
	return response.Result, nil
}

func (c *Client) Ping(ctx context.Context) error {
	result, err := c.RPC(ctx, MethodPing, nil)
	if err == nil && result != "pong" {
		return fmt.Errorf("NIP-46 ping returned %q", result)
	}
	return err
}

func (c *Client) GetPublicKey(ctx context.Context) (nostr.PubKey, error) {
	c.mu.RLock()
	cached := c.userPub
	c.mu.RUnlock()
	if cached != nostr.ZeroPK {
		return cached, nil
	}
	result, err := c.RPC(ctx, MethodGetPublicKey, nil)
	if err != nil {
		return nostr.ZeroPK, err
	}
	pk, err := nostrhex.PubKey(result)
	if err != nil {
		return nostr.ZeroPK, fmt.Errorf("invalid NIP-46 user pubkey: %w", err)
	}
	c.mu.Lock()
	c.userPub = pk
	c.mu.Unlock()
	return pk, nil
}

func (c *Client) SignEvent(ctx context.Context, event *nostr.Event) error {
	if event == nil {
		return fmt.Errorf("NIP-46 sign_event requires event")
	}
	template := *event
	if template.Tags == nil {
		template.Tags = nostr.Tags{}
	}
	unsigned := struct {
		Kind      nostr.Kind      `json:"kind"`
		Content   string          `json:"content"`
		Tags      nostr.Tags      `json:"tags"`
		CreatedAt nostr.Timestamp `json:"created_at"`
	}{template.Kind, template.Content, template.Tags, template.CreatedAt}
	payload, err := encodeJSON(unsigned)
	if err != nil {
		return err
	}
	result, err := c.RPC(ctx, MethodSignEvent, []string{payload})
	if err != nil {
		return err
	}
	var signed nostr.Event
	if err := json.Unmarshal([]byte(result), &signed); err != nil {
		return fmt.Errorf("decode NIP-46 signed event: %w", err)
	}
	pk, err := c.GetPublicKey(ctx)
	if err != nil {
		return err
	}
	if signed.PubKey != pk || !signed.CheckID() || !signed.VerifySignature() {
		return fmt.Errorf("NIP-46 signer returned invalid event")
	}
	if field := changedUnsignedField(template, signed); field != "" {
		return fmt.Errorf("NIP-46 signer changed unsigned event field %q", field)
	}
	*event = signed
	return nil
}

// changedUnsignedField reports the first unsigned field the signer altered.
// Tags compare by value, so a signer that returns [] for an empty tag list
// is not treated as having changed it.
func changedUnsignedField(template, signed nostr.Event) string {
	switch {
	case signed.Kind != template.Kind:
		return "kind"
	case signed.Content != template.Content:
		return "content"
	case signed.CreatedAt != template.CreatedAt:
		return "created_at"
	case !slices.EqualFunc(signed.Tags, template.Tags, func(a, b nostr.Tag) bool { return slices.Equal(a, b) }):
		return "tags"
	}
	return ""
}

func (c *Client) Encrypt(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return c.RPC(ctx, MethodNIP44Encrypt, []string{recipient.Hex(), plaintext})
}
func (c *Client) Decrypt(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return c.RPC(ctx, MethodNIP44Decrypt, []string{sender.Hex(), ciphertext})
}

// DeriveMemoryAddress requests the NIP-CAS-0012 address, never the key used to derive it.
func (c *Client) DeriveMemoryAddress(ctx context.Context, owner nostr.PubKey, slug string) (string, error) {
	if owner == nostr.ZeroPK || !nipae.ValidSlug(slug) {
		return "", errors.New("invalid NIP-46 memory derivation input")
	}
	address, err := c.RPC(ctx, MethodNIP44Derive, []string{owner.Hex(), MemoryDeriveLabel, slug})
	if err != nil {
		var refusal *RPCError
		if errors.As(err, &refusal) && refusal.Method == MethodNIP44Derive && refusal.Message == "unsupported NIP-46 method" {
			return "", nipae.ErrDerivationUnavailable
		}
		return "", err
	}
	if raw, err := hex.DecodeString(address); err != nil || len(raw) != 32 || hex.EncodeToString(raw) != address {
		return "", errors.New("invalid NIP-46 memory derivation result")
	}
	return address, nil
}

func (c *Client) EncryptNIP04(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return c.RPC(ctx, MethodNIP04Encrypt, []string{recipient.Hex(), plaintext})
}
func (c *Client) DecryptNIP04(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return c.RPC(ctx, MethodNIP04Decrypt, []string{sender.Hex(), ciphertext})
}
func (c *Client) Nip04Encrypt(ctx context.Context, plaintext string, recipient nostr.PubKey) (string, error) {
	return c.EncryptNIP04(ctx, plaintext, recipient)
}
func (c *Client) Nip04Decrypt(ctx context.Context, ciphertext string, sender nostr.PubKey) (string, error) {
	return c.DecryptNIP04(ctx, ciphertext, sender)
}

func (c *Client) SwitchRelays(ctx context.Context) ([]string, error) {
	result, err := c.RPC(ctx, MethodSwitchRelays, nil)
	if err != nil {
		return nil, err
	}
	if result == "" || result == "null" {
		return nil, nil
	}
	var relays []string
	if err := json.Unmarshal([]byte(result), &relays); err != nil {
		return nil, fmt.Errorf("decode NIP-46 relay switch: %w", err)
	}
	relays, err = normalizeRelayURLs(relays)
	if err != nil || len(relays) == 0 {
		if err == nil {
			err = fmt.Errorf("empty NIP-46 relay switch")
		}
		return nil, err
	}
	if err := c.replaceSubscription(relays); err != nil {
		return nil, err
	}
	return relays, nil
}

func (c *Client) Logout(ctx context.Context) error {
	result, err := c.RPC(ctx, MethodLogout, nil)
	if err != nil {
		c.Close()
		return err
	}
	if result != "ack" {
		c.Close()
		return fmt.Errorf("NIP-46 logout returned %q", result)
	}
	c.Close()
	return nil
}

func (c *Client) Close() {
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Lock()
	if c.subCancel != nil {
		c.subCancel()
		c.subCancel = nil
	}
	c.clientKey = nostr.SecretKey{}
	c.mu.Unlock()
	if t, ok := c.transport.(*PoolTransport); ok && t.owned {
		t.Pool.Close("NIP-46 client closed")
	}
}

func (c *Client) Relays() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.relays...)
}
func (c *Client) RemoteSignerPubKey() nostr.PubKey { return c.remoteSigner }
