package secrets

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDarwinVaultStdinOnly(t *testing.T) {
	b := osBackend{}
	const marker = "fixture-secret-\n-not-for-argv"
	args, stdin, err := b.setCommand(`name "with quote" \`, marker)
	if err != nil || !slices.Equal(args, []string{"-i"}) {
		t.Fatalf("unexpected stdin adapter: %v", err)
	}
	if bytes.Count(stdin, []byte{'\n'}) != 1 || bytes.Contains(stdin, []byte(marker)) {
		t.Fatal("secret is not encoded into exactly one command")
	}
	if _, _, err := b.setCommand("key\nexit", marker); !errors.Is(err, ErrVaultDenied) {
		t.Fatal("newline account was accepted")
	}
	if _, _, err := b.setCommand("key", strings.Repeat("x", securityLineLimit)); !errors.Is(err, ErrVaultDenied) {
		t.Fatal("overlong command was accepted")
	}
	const lockedMessage = "security: SecKeychainItemModifyContent: User interaction is not allowed.\n"
	for _, tc := range []struct {
		code   int
		stderr string
		want   error
	}{
		{36, "", ErrVaultLocked}, {44, "", ErrVaultNotFound}, {128, "", ErrVaultDenied}, {51, "", ErrVaultDenied}, {45, lockedMessage, ErrVaultLocked},
	} {
		if err := securityStatus(tc.code, []byte(tc.stderr)); !errors.Is(err, tc.want) {
			t.Fatalf("status %d: %v", tc.code, err)
		}
	}
}

func TestDarwinVaultRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.keychain-db")
	stderr, err := runSecurity([]string{"create-keychain", "-p", "fixture-only-not-a-secret", path}, nil)
	if err != nil {
		t.Fatalf("create isolated fixture keychain: %v (%s)", err, stderr)
	}
	t.Cleanup(func() {
		if _, err := runSecurity([]string{"delete-keychain", path}, nil); err != nil {
			t.Errorf("delete isolated fixture keychain: %v", err)
		}
	})
	b := osBackend{keychain: path}
	const account = `fixture with "quote" and \`
	if _, found, err := b.Get(account); found || err != nil {
		t.Fatalf("initial lookup found=%t err=%v", found, err)
	}
	for _, value := range []string{"plain", "68656c6c6f", `has "quotes"`, `literal \ slash`, "line\nbinary\x00é", ""} {
		if err := b.Set(account, value); err != nil {
			t.Fatalf("set: %v", err)
		}
		if got, found, err := b.Get(account); !found || err != nil || got != value {
			t.Fatalf("round trip failed (length %d): found=%t err=%v", len(value), found, err)
		}
	}
	if err := b.Delete(account); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(account); err != nil {
		t.Fatal(err)
	}
	if _, found, err := b.Get(account); found || err != nil {
		t.Fatalf("after delete: found=%t err=%v", found, err)
	}
}
