package agent

import (
	"context"
	"testing"
	"time"
)

func TestProviderProfileCredentialStateIsolation(t *testing.T) {
	registry := NewProviderKeyRingRegistry()
	a := registry.ConfigureProfile("account-a", []string{"shared-key"})
	b := registry.ConfigureProfile("account-b", []string{"shared-key"})
	if a == b {
		t.Fatal("profiles shared a ring")
	}
	leaseA, ok := a.Acquire(nil)
	if !ok {
		t.Fatal("profile A unavailable")
	}
	leaseB, ok := b.Acquire(nil)
	if !ok {
		t.Fatal("profile B unavailable")
	}
	ctxA := a.withCredentialState(context.Background(), leaseA)
	ctxB := b.withCredentialState(context.Background(), leaseB)
	stateA, stateB := credentialStateFrom(ctxA, leaseA.Key), credentialStateFrom(ctxB, leaseB.Key)
	if stateA == nil || stateB == nil || credentialStateFrom(ctxA, "other-credential") != nil {
		t.Fatal("credential scope did not match its lease")
	}
	stateA.oauth.access, stateA.oauth.expiry = "refreshed-a", time.Now().Add(time.Hour)
	stateB.oauth.access, stateB.oauth.expiry = "refreshed-b", time.Now().Add(time.Hour)
	p := &AnthropicProvider{APIKey: leaseA.Key}
	for _, tc := range []struct {
		ctx   context.Context
		token string
	}{{ctxA, "refreshed-a"}, {ctxB, "refreshed-b"}} {
		got, err := p.resolveOAuthToken(tc.ctx, "old-access", "")
		if err != nil || got != tc.token {
			t.Fatalf("wrong profile refresh state: %v", err)
		}
	}
	stateA.gemini.store("same-prompt", "cache-a", time.Now().Add(time.Hour))
	if _, ok := stateB.gemini.lookup("same-prompt"); ok {
		t.Fatal("cache hit crossed profiles")
	}
	a.MarkRateLimited(leaseA, time.Now().Add(time.Hour))
	if _, ok := a.Acquire(nil); ok {
		t.Fatal("profile A bypassed cooldown")
	}
	if _, ok := b.Acquire(nil); !ok {
		t.Fatal("profile A cooldown leaked into B")
	}
	if got := registry.ConfigureProfile("account-a", []string{"shared-key"}); got != a {
		t.Fatal("unchanged refresh discarded state")
	}
	if got := registry.ConfigureProfile("account-a", []string{"new-key"}); got == a {
		t.Fatal("rotated credential retained stale profile state")
	}
	if got := registry.ConfigureProfile("account-b", []string{"shared-key"}); got != b {
		t.Fatal("refresh changed sibling profile")
	}
}
