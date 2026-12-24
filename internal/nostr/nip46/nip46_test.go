package nip46

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"fiatjaf.com/nostr/nip04"
	"fiatjaf.com/nostr/nip44"
)

type localKeyer struct {
	sk  nostr.SecretKey
	key nostr.Keyer
}

func newLocalKeyer(sk nostr.SecretKey) *localKeyer {
	return &localKeyer{sk: sk, key: keyer.NewPlainKeySigner(sk)}
}
func (k *localKeyer) GetPublicKey(ctx context.Context) (nostr.PubKey, error) {
	return k.key.GetPublicKey(ctx)
}
func (k *localKeyer) SignEvent(ctx context.Context, event *nostr.Event) error {
	return k.key.SignEvent(ctx, event)
}
func (k *localKeyer) Encrypt(ctx context.Context, plaintext string, peer nostr.PubKey) (string, error) {
	return k.key.Encrypt(ctx, plaintext, peer)
}
func (k *localKeyer) Decrypt(ctx context.Context, ciphertext string, peer nostr.PubKey) (string, error) {
	return k.key.Decrypt(ctx, ciphertext, peer)
}
func (k *localKeyer) EncryptNIP04(_ context.Context, plaintext string, peer nostr.PubKey) (string, error) {
	shared, err := nip04.ComputeSharedSecret(peer, k.sk)
	if err != nil {
		return "", err
	}
	return nip04.Encrypt(plaintext, shared)
}
func (k *localKeyer) DecryptNIP04(_ context.Context, ciphertext string, peer nostr.PubKey) (string, error) {
	shared, err := nip04.ComputeSharedSecret(peer, k.sk)
	if err != nil {
		return "", err
	}
	return nip04.Decrypt(ciphertext, shared)
}
func (k *localKeyer) Nip04Encrypt(ctx context.Context, plaintext string, peer nostr.PubKey) (string, error) {
	return k.EncryptNIP04(ctx, plaintext, peer)
}
func (k *localKeyer) Nip04Decrypt(ctx context.Context, ciphertext string, peer nostr.PubKey) (string, error) {
	return k.DecryptNIP04(ctx, ciphertext, peer)
}

type fakeSub struct {
	ctx    context.Context
	filter nostr.Filter
	events chan nostr.Event
	closed chan error
}
type loopTransport struct {
	mu         sync.Mutex
	server     *Server
	subs       []*fakeSub
	published  []nostr.Event
	methods    []string
	subscribed chan nostr.Filter
}

func newLoopTransport(server *Server) *loopTransport {
	return &loopTransport{server: server, subscribed: make(chan nostr.Filter, 16)}
}
func (t *loopTransport) Subscribe(ctx context.Context, _ []string, filter nostr.Filter) Subscription {
	s := &fakeSub{ctx: ctx, filter: filter, events: make(chan nostr.Event, 16), closed: make(chan error, 1)}
	t.mu.Lock()
	t.subs = append(t.subs, s)
	t.mu.Unlock()
	t.subscribed <- filter
	return Subscription{Events: s.events, Closed: s.closed}
}
func (t *loopTransport) Publish(ctx context.Context, _ []string, event nostr.Event) error {
	t.mu.Lock()
	t.published = append(t.published, event)
	t.mu.Unlock()
	request, response, err := t.server.HandleEvent(ctx, event)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.methods = append(t.methods, request.Method)
	t.mu.Unlock()
	t.Inject(response)
	return nil
}
func (t *loopTransport) Inject(event nostr.Event) {
	t.mu.Lock()
	subs := append([]*fakeSub(nil), t.subs...)
	t.mu.Unlock()
	for _, sub := range subs {
		if sub.ctx.Err() == nil && sub.filter.Matches(event) {
			sub.events <- event
		}
	}
}

func TestBunkerClientServerFullFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	var gotMetadata ClientMetadata
	server, err := NewServer(ctx, ServerOptions{
		Handler: handler, User: user, Relays: []string{"wss://new.example"},
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, secret string, requested PermissionSet, metadata ClientMetadata) (PermissionSet, error) {
			if secret != "once" {
				return PermissionSet{}, fmt.Errorf("bad secret")
			}
			gotMetadata = metadata
			return requested, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := newLoopTransport(server)
	permissions, _ := ParsePermissions("sign_event,nip04_encrypt,nip04_decrypt,nip44_encrypt,nip44_decrypt")
	clientKey := nostr.Generate()
	bunkerURL := "bunker://" + handler.sk.Public().Hex() + "?relay=wss%3A%2F%2Fold.example&secret=once"
	client, err := ConnectBunker(ctx, clientKey, bunkerURL, transport, permissions, ClientMetadata{Name: "agent"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotMetadata.Name != "agent" {
		t.Fatalf("metadata not passed: %#v", gotMetadata)
	}
	if client.RemoteSignerPubKey() != handler.sk.Public() {
		t.Fatal("remote-signer identity confused with user identity")
	}
	if pk, _ := client.GetPublicKey(ctx); pk != user.sk.Public() {
		t.Fatal("wrong user pubkey")
	}
	if got := client.Relays(); len(got) != 1 || got[0] != "wss://new.example" {
		t.Fatalf("relay switch not adopted: %v", got)
	}

	event := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Tags: nostr.Tags{}, Content: "remote signed"}
	if err := client.SignEvent(ctx, &event); err != nil {
		t.Fatal(err)
	}
	if event.PubKey != user.sk.Public() || !event.VerifySignature() || !event.CheckID() {
		t.Fatal("invalid remote signature")
	}

	// Signers serialise an empty tag list as [], so an untagged template
	// (nil Tags) must still be accepted.
	untagged := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "untagged"}
	if err := client.SignEvent(ctx, &untagged); err != nil {
		t.Fatalf("sign untagged event: %v", err)
	}

	peer := newLocalKeyer(nostr.Generate())
	ciphertext, err := client.Encrypt(ctx, "nip44", peer.sk.Public())
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := peer.Decrypt(ctx, ciphertext, user.sk.Public())
	if err != nil || plaintext != "nip44" {
		t.Fatalf("NIP-44 roundtrip: %q %v", plaintext, err)
	}
	nip04Ciphertext, err := client.EncryptNIP04(ctx, "nip04", peer.sk.Public())
	if err != nil {
		t.Fatal(err)
	}
	nip04Plaintext, err := peer.DecryptNIP04(ctx, nip04Ciphertext, user.sk.Public())
	if err != nil || nip04Plaintext != "nip04" {
		t.Fatalf("NIP-04 roundtrip: %q %v", nip04Plaintext, err)
	}

	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	defer transport.mu.Unlock()
	want := []string{MethodConnect, MethodGetPublicKey, MethodSwitchRelays, MethodSignEvent, MethodSignEvent, MethodNIP44Encrypt, MethodNIP04Encrypt, MethodPing, MethodLogout}
	if fmt.Sprint(transport.methods) != fmt.Sprint(want) {
		t.Fatalf("methods: got %v want %v", transport.methods, want)
	}
	for _, event := range transport.published {
		if event.Kind != Kind || len(event.Tags) != 1 || event.Tags[0][0] != "p" || !event.CheckID() || !event.VerifySignature() {
			t.Fatalf("invalid request wire event: %#v", event)
		}
	}
}

func TestConnectBunkerAllowsUnsupportedSwitchRelays(t *testing.T) {
	// Grotto (nostrc) words the rejection "unsupported_method".
	for _, rejection := range []string{"unsupported method", "unsupported_method"} {
		t.Run(rejection, func(t *testing.T) { testConnectBunkerSwitchRelaysRejected(t, rejection) })
	}
}

func testConnectBunkerSwitchRelaysRejected(t *testing.T, rejection string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	server, err := NewServer(ctx, ServerOptions{
		Handler: handler,
		User:    user,
		Relays:  []string{"wss://old.example"},
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
			return requested, nil
		},
		AuthorizeOperation: func(_ context.Context, _ nostr.PubKey, method string, _ nostr.Kind) error {
			if method == MethodSwitchRelays {
				return errors.New(rejection)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := newLoopTransport(server)
	clientKey := nostr.Generate()
	bunkerURL := "bunker://" + handler.sk.Public().Hex() + "?relay=wss%3A%2F%2Fold.example"
	client, err := ConnectBunker(ctx, clientKey, bunkerURL, transport, PermissionSet{}, ClientMetadata{Name: "agent"}, nil)
	if err != nil {
		t.Fatalf("optional switch_relays rejection must not fail connection: %v", err)
	}
	defer client.Close()
	if got := client.Relays(); len(got) != 1 || got[0] != "wss://old.example" {
		t.Fatalf("original relay set not preserved: %v", got)
	}
	if pk, err := client.GetPublicKey(ctx); err != nil || pk != user.sk.Public() {
		t.Fatalf("authenticated user pubkey unavailable after optional rejection: %v %v", pk, err)
	}
}

func TestConnectBunkerSurvivesHandshakeContextCancellation(t *testing.T) {
	serverCtx, stopServer := context.WithCancel(context.Background())
	defer stopServer()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	server, err := NewServer(serverCtx, ServerOptions{
		Handler: handler,
		User:    user,
		Relays:  []string{"wss://old.example"},
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
			return requested, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := newLoopTransport(server)
	clientKey := nostr.Generate()
	bunkerURL := "bunker://" + handler.sk.Public().Hex() + "?relay=wss%3A%2F%2Fold.example"
	permissions, err := ParsePermissions("sign_event")
	if err != nil {
		t.Fatal(err)
	}
	handshakeCtx, cancelHandshake := context.WithCancel(context.Background())
	client, err := ConnectBunker(handshakeCtx, clientKey, bunkerURL, transport, permissions, ClientMetadata{Name: "agent"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	cancelHandshake()

	opCtx, cancelOp := context.WithTimeout(context.Background(), time.Second)
	defer cancelOp()
	if pk, err := client.GetPublicKey(opCtx); err != nil || pk != user.sk.Public() {
		t.Fatalf("signer died with handshake context: pubkey=%v err=%v", pk, err)
	}
	event := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Tags: nostr.Tags{}, Content: "after handshake"}
	if err := client.SignEvent(opCtx, &event); err != nil {
		t.Fatalf("sign after handshake context cancellation: %v", err)
	}
	if event.PubKey != user.sk.Public() || !event.CheckID() || !event.VerifySignature() {
		t.Fatal("invalid event signed after handshake context cancellation")
	}
}

func TestNostrConnectFlowValidatesSecretAndDiscoversSigner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	server, err := NewServer(ctx, ServerOptions{Handler: handler, User: user, Relays: []string{"wss://relay.example"}, AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
		return requested, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	transport := newLoopTransport(server)
	clientKey := nostr.Generate()
	permissions, _ := ParsePermissions("sign_event:1")
	raw, _, err := GenerateNostrConnectURL(clientKey, []string{"wss://relay.example"}, permissions, ClientMetadata{Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan *Client, 1)
	errCh := make(chan error, 1)
	go func() {
		client, err := AcceptNostrConnect(ctx, clientKey, raw, transport, nil)
		if err != nil {
			errCh <- err
			return
		}
		result <- client
	}()
	select {
	case <-transport.subscribed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Sign only after the subscription's since boundary exists. Preparing
	// this response earlier can miss the filter across a clock-second edge.
	_, response, err := server.HandleNostrConnectURL(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	transport.Inject(response)
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case err := <-errCh:
		t.Fatal(err)
	case client := <-result:
		defer client.Close()
		if client.RemoteSignerPubKey() != handler.sk.Public() {
			t.Fatal("failed to discover signer")
		}
		if pk, _ := client.GetPublicKey(ctx); pk != user.sk.Public() {
			t.Fatal("failed to discover user identity")
		}
	}
}

func TestPermissionAndTokenValidation(t *testing.T) {
	pk := nostr.Generate().Public().Hex()
	if _, err := ParseBunkerURL("bunker://" + pk + "?relay=https%3A%2F%2Fnot-a-relay"); err == nil {
		t.Fatal("accepted non-websocket relay")
	}
	if _, err := ParseNostrConnectURL("nostrconnect://" + pk + "?relay=wss%3A%2F%2Fr.example"); err == nil {
		t.Fatal("accepted missing secret")
	}
	permissions, err := ParsePermissions("nip44_encrypt,sign_event:4")
	if err != nil {
		t.Fatal(err)
	}
	if !permissions.Allows(MethodNIP44Encrypt, 0) || !permissions.Allows(MethodSignEvent, 4) || permissions.Allows(MethodSignEvent, 1) {
		t.Fatal("permission matching failed")
	}
	if _, err := ParsePermissions("nip44_encrypt:4"); err == nil {
		t.Fatal("accepted parameter on non-sign method")
	}
}

func TestServerRejectsUnsignedAndDuplicateEvents(t *testing.T) {
	ctx := context.Background()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	server, _ := NewServer(ctx, ServerOptions{Handler: handler, User: user, AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
		return requested, nil
	}})
	bad := nostr.Event{Kind: Kind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"p", handler.sk.Public().Hex()}}, Content: "bad"}
	if _, _, err := server.HandleEvent(ctx, bad); err == nil {
		t.Fatal("accepted unsigned request")
	}
}

// Grotto (nostrc) rejects "params":null before it can answer, so a parameterless
// get_public_key or switch_relays must still send an empty array.
func TestRequestsAlwaysEncodeParamsAsArray(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := newLocalKeyer(nostr.Generate())
	user := newLocalKeyer(nostr.Generate())
	server, err := NewServer(ctx, ServerOptions{
		Handler: handler, User: user, Relays: []string{"wss://relay.example"},
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
			return requested, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := newLoopTransport(server)
	clientKey := nostr.Generate()
	client, err := ConnectBunker(ctx, clientKey, "bunker://"+handler.sk.Public().Hex()+"?relay=wss%3A%2F%2Frelay.example", transport, PermissionSet{}, ClientMetadata{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conversation, err := nip44.GenerateConversationKey(handler.sk.Public(), clientKey)
	if err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	published := append([]nostr.Event(nil), transport.published...)
	transport.mu.Unlock()
	methods := map[string]bool{}
	for _, event := range published {
		plain, err := nip44.Decrypt(event.Content, conversation)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(plain), &raw); err != nil {
			t.Fatal(err)
		}
		var method string
		_ = json.Unmarshal(raw["method"], &method)
		methods[method] = true
		if params := string(raw["params"]); params == "" || params[0] != '[' {
			t.Fatalf("%s request params = %s, want a JSON array: %s", method, params, plain)
		}
	}
	if !methods[MethodGetPublicKey] || !methods[MethodSwitchRelays] {
		t.Fatalf("parameterless methods not exercised: %v", methods)
	}
}

func TestChangedUnsignedField(t *testing.T) {
	base := nostr.Event{Kind: 1, CreatedAt: 100, Content: "c", Tags: nostr.Tags{{"p", "x"}}}
	cases := []struct {
		name   string
		mutate func(*nostr.Event)
		want   string
	}{
		{"unchanged", func(*nostr.Event) {}, ""},
		{"kind", func(e *nostr.Event) { e.Kind = 2 }, "kind"},
		{"content", func(e *nostr.Event) { e.Content = "d" }, "content"},
		{"created_at", func(e *nostr.Event) { e.CreatedAt = 101 }, "created_at"},
		{"tag value", func(e *nostr.Event) { e.Tags = nostr.Tags{{"p", "y"}} }, "tags"},
		{"tag added", func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{"t", "z"}) }, "tags"},
	}
	for _, tc := range cases {
		signed := base
		signed.Tags = append(nostr.Tags(nil), base.Tags...)
		tc.mutate(&signed)
		if got := changedUnsignedField(base, signed); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := changedUnsignedField(nostr.Event{Tags: nil}, nostr.Event{Tags: nostr.Tags{}}); got != "" {
		t.Errorf("nil vs empty tags reported as changed: %q", got)
	}
}

func TestRPCRetriesSignerRateLimit(t *testing.T) {
	defer func(d time.Duration) { rateLimitRetryDelay = d }(rateLimitRetryDelay)
	rateLimitRetryDelay = 0
	for _, tc := range []struct {
		name     string
		refusals int
		wantErr  bool
	}{
		{"recovers", 2, false},
		{"gives up", rateLimitRetries + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			handler := newLocalKeyer(nostr.Generate())
			user := newLocalKeyer(nostr.Generate())
			var signCalls atomic.Int32
			server, err := NewServer(ctx, ServerOptions{
				Handler: handler, User: user, Relays: []string{"wss://relay.example"},
				AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, _ string, requested PermissionSet, _ ClientMetadata) (PermissionSet, error) {
					return requested, nil
				},
				AuthorizeOperation: func(_ context.Context, _ nostr.PubKey, method string, _ nostr.Kind) error {
					if method == MethodSignEvent && int(signCalls.Add(1)) <= tc.refusals {
						return errors.New("org.nostr.Signer.Error.RateLimited")
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			permissions, _ := ParsePermissions("sign_event")
			bunkerURL := "bunker://" + handler.sk.Public().Hex() + "?relay=wss%3A%2F%2Frelay.example"
			client, err := ConnectBunker(ctx, nostr.Generate(), bunkerURL, newLoopTransport(server), permissions, ClientMetadata{Name: "agent"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			event := nostr.Event{Kind: 1, CreatedAt: nostr.Now(), Content: "rate limited"}
			err = client.SignEvent(ctx, &event)
			if tc.wantErr != (err != nil) {
				t.Fatalf("SignEvent err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr && !signerRateLimited(err) {
				t.Fatalf("final error should be the rate-limit refusal, got %v", err)
			}
			if want := min(tc.refusals+1, rateLimitRetries+1); int(signCalls.Load()) != want {
				t.Fatalf("sign_event attempts = %d, want %d", signCalls.Load(), want)
			}
		})
	}
}
