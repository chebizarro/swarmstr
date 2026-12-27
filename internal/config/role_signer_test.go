package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"metiq/internal/nostr/nip46"
)

// In-process transport for the existing NIP-46 server fixture. No relay or
// signer credentials are needed to exercise the real client protocol.
type roleSignerLoop struct {
	server  *nip46.Server
	events  chan nostr.Event
	methods []string
}

func (l *roleSignerLoop) Subscribe(_ context.Context, _ []string, _ nostr.Filter) nip46.Subscription {
	l.events = make(chan nostr.Event, 1)
	return nip46.Subscription{Events: l.events, Closed: make(chan error)}
}

func (l *roleSignerLoop) Publish(ctx context.Context, _ []string, event nostr.Event) error {
	req, response, err := l.server.HandleEvent(ctx, event)
	if err != nil {
		return err
	}
	l.methods = append(l.methods, req.Method)
	l.events <- response
	return nil
}

func TestRoleSignerSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg := RoleAgentConfig{StateDir: dir, BunkerFile: filepath.Join(dir, "invitation")}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := "ws://" + listener.Addr().String()
	listener.Close()
	handler, user := keyer.NewPlainKeySigner(nostr.Generate()), keyer.NewPlainKeySigner(nostr.Generate())
	opts := nip46.ServerOptions{
		Handler: handler, User: user,
		AuthorizeConnect: func(_ context.Context, _ nostr.PubKey, secret string, p nip46.PermissionSet, _ nip46.ClientMetadata) (nip46.PermissionSet, error) {
			if secret != "fixture-invite" {
				return p, errors.New("invalid invitation")
			}
			return p, nil
		},
	}
	signer, err := nip46.NewServer(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	loop := &roleSignerLoop{server: signer}
	u := url.URL{Scheme: "bunker", Host: signer.HandlerPubKey().Hex(), RawQuery: url.Values{"relay": {relay}, "secret": {"fixture-invite"}}.Encode()}
	if err := os.WriteFile(cfg.BunkerFile, []byte(u.String()), 0600); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "nip46-client.key")

	t.Run("pair", func(t *testing.T) {
		client, err := resolveRoleSigner(ctx, cfg, loop)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if len(loop.methods) == 0 || loop.methods[0] != nip46.MethodConnect {
			t.Fatal("did not pair")
		}
		for _, p := range []string{key, key + ".session.json"} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0600 {
				t.Fatal("role signer file not private")
			}
		}
		raw, _ := os.ReadFile(key)
		metadata, _ := os.ReadFile(key + ".session.json")
		if strings.Contains(string(metadata), "fixture-invite") || strings.Contains(string(metadata), strings.TrimSpace(string(raw))) {
			t.Fatal("credentials leaked into session metadata")
		}
	})
	if err := os.Remove(cfg.BunkerFile); err != nil {
		t.Fatal(err)
	}
	t.Run("resume without invitation", func(t *testing.T) {
		loop.methods = nil
		cfg.ClientKeyFile = key
		client, err := resolveRoleSigner(ctx, cfg, loop)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		event := nostr.Event{Kind: 1, CreatedAt: nostr.Now()}
		if err := client.SignEvent(ctx, &event); err != nil {
			t.Fatal(err)
		}
		if event.PubKey != signer.UserPubKey() || !event.VerifySignature() {
			t.Fatal("wrong resumed signer")
		}
		if got := fmt.Sprint(loop.methods); got != "[get_public_key sign_event]" {
			t.Fatalf("unexpected RPCs: %s", got)
		}
	})
	t.Run("refused", func(t *testing.T) {
		loop.server, err = nip46.NewServer(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		loop.methods = nil
		if _, err := resolveRoleSigner(ctx, cfg, loop); err == nil || !strings.Contains(err.Error(), "a new invitation is needed") {
			t.Fatalf("expected clear refusal, got %v", err)
		}
		if got := fmt.Sprint(loop.methods); got != "[get_public_key]" {
			t.Fatalf("unexpected RPCs: %s", got)
		}
	})
}
