package nostrhex

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

func TestRejectsNonHexOnEveryArchitecture(t *testing.T) {
	for _, s := range []string{
		strings.Repeat("s", 64),
		strings.Repeat("a", 63) + "g",
		strings.Repeat("0", 63) + " ",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		"",
	} {
		if _, err := ID(s); err == nil {
			t.Errorf("ID(%q) accepted invalid hex", s)
		}
		if _, err := PubKey(s); err == nil {
			t.Errorf("PubKey(%q) accepted invalid hex", s)
		}
		if Valid(s) {
			t.Errorf("Valid(%q) = true", s)
		}
	}
}

func TestParsesValidHex(t *testing.T) {
	sk := nostr.Generate()
	pk := sk.Public()
	got, err := PubKey(pk.Hex())
	if err != nil || got != pk {
		t.Fatalf("PubKey(%s) = %v, %v", pk.Hex(), got, err)
	}
	if _, err := PubKey(strings.ToUpper(pk.Hex())); err != nil {
		t.Fatalf("uppercase hex rejected: %v", err)
	}
	ev := nostr.Event{Kind: 1, CreatedAt: nostr.Now()}
	ev.Sign(sk)
	if id, err := ID(ev.ID.Hex()); err != nil || id != ev.ID {
		t.Fatalf("ID(%s) = %v, %v", ev.ID.Hex(), id, err)
	}
	// 64 hex chars that are not a curve point are still rejected as pubkeys.
	if _, err := PubKey(strings.Repeat("f", 64)); err == nil {
		t.Fatal("off-curve pubkey accepted")
	}
}

// Raw nostr hex helpers silently accept non-hex on amd64 (AVX2 xhex), so all
// non-test metiq code must go through this package.
func TestNoRawNostrHexParsing(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s", root)
	}
	raw := regexp.MustCompile(`\bnostr\.(IDFromHex|MustIDFromHex|PubKeyFromHex|PubKeyFromHexCheap|MustPubKeyFromHex)\(`)
	self, _ := filepath.Abs(".")
	var offenders []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".repoprompt-worktrees", "testdata":
				return filepath.SkipDir
			}
			if path == self {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			if raw.MatchString(line) {
				rel, _ := filepath.Rel(root, path)
				offenders = append(offenders, rel+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("use metiq/internal/nostr/nostrhex instead of raw nostr hex parsing:\n  %s", strings.Join(offenders, "\n  "))
	}
}
