package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type lockedVault struct{}

func (lockedVault) Name() string                     { return "locked-vault" }
func (lockedVault) ProtectedAtRest() bool            { return true }
func (lockedVault) Get(string) (string, bool, error) { return "", false, ErrVaultLocked }
func (lockedVault) Set(string, string) error         { return ErrVaultLocked }
func (lockedVault) Delete(string) error              { return ErrVaultLocked }

func TestLockedVaultDoesNotFallBack(t *testing.T) {
	dir := t.TempDir()
	store := NewStore([]string{filepath.Join(dir, "missing.env")})
	fallback := filepath.Join(dir, "fallback.json")
	store.SetMCPAuthPath(fallback)
	store.SetBackend(lockedVault{})
	if err := store.PutMCPCredential("fixture", MCPAuthCredential{AccessToken: "fixture-only"}); !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(fallback); !os.IsNotExist(err) {
		t.Fatalf("unexpected fallback artifact: %v", err)
	}
	if _, found := store.GetMCPCredential("fixture"); found {
		t.Fatal("failed write became visible")
	}
	store.fallback = &lifecycleMemoryBackend{items: map[string]string{"team/token": "old-value", "gateway-store/TOKEN": "old-value", mcpAuthBackendKey: `{"records":{"fixture":{"accessToken":"old-value"}}}`}}
	l := NewLifecycle(store)
	for _, ref := range []SecretRef{{Source: SecretRefStore, Provider: "team", ID: "token"}, StoredSecretRef("TOKEN")} {
		if value, err := l.ResolveRef(context.Background(), ref); value != "" || !errors.Is(err, ErrVaultLocked) {
			t.Fatalf("locked lookup returned value or wrong error: %v", err)
		}
	}
	store.mu.Lock()
	err := store.loadMCPAuthLocked()
	store.mu.Unlock()
	if !errors.Is(err, ErrVaultLocked) {
		t.Fatalf("reload: %v", err)
	}
	if _, found := store.GetMCPCredential("fixture"); found {
		t.Fatal("reload read plaintext fallback")
	}
	t.Setenv("METIQ_NATIVE_VAULT_FIXTURE", "explicit-env")
	if got, err := l.ResolveRef(context.Background(), SecretRef{Source: SecretRefEnv, ID: "METIQ_NATIVE_VAULT_FIXTURE"}); got != "explicit-env" || err != nil {
		t.Fatalf("explicit env ref did not resolve: %v", err)
	}
}
