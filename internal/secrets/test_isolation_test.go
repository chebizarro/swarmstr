package secrets

import "testing"

// TestNewStoreHasNoOperatorWritePathUnderTest pins the guard that keeps test
// binaries from replacing the operator's real keychain record set or
// ~/.metiq/mcp-auth.json.
func TestNewStoreHasNoOperatorWritePathUnderTest(t *testing.T) {
	store := NewStore(nil)
	if store.backend != nil {
		t.Fatalf("NewStore under test selected backend %q; want none", store.backend.Name())
	}
	if store.mcpAuthPath != "" {
		t.Fatalf("NewStore under test defaulted mcpAuthPath to %q; want empty", store.mcpAuthPath)
	}
	if err := store.PutMCPCredential("isolation-probe", MCPAuthCredential{AccessToken: "probe"}); err != nil {
		t.Fatalf("PutMCPCredential: %v", err)
	}
	if _, ok := store.GetMCPCredential("isolation-probe"); !ok {
		t.Fatal("credential not retained in memory")
	}
}
