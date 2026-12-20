// Package nostrhex parses hex-encoded Nostr event IDs and public keys with
// the same strictness on every architecture.
//
// fiatjaf.com/nostr decodes hex with github.com/templexxx/xhex, whose AVX2
// path on amd64 does not reject non-hex bytes: there, nostr.IDFromHex and
// nostr.PubKeyFromHex accept strings such as 64 × "s" and return garbage,
// while arm64 rejects them. Metiq code must parse IDs and pubkeys taken from
// tags, filters, configuration and RPC parameters through this package so
// validation does not depend on the host CPU. A guard test forbids the raw
// helpers outside this package.
package nostrhex

import (
	"fmt"

	"fiatjaf.com/nostr"
)

// Valid reports whether s is exactly 64 hexadecimal characters.
func Valid(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

func check(kind, s string) error {
	if len(s) != 64 {
		return fmt.Errorf("%s should be 64-char hex, got %d chars", kind, len(s))
	}
	if !Valid(s) {
		return fmt.Errorf("%s %q is not valid hex", kind, s)
	}
	return nil
}

// ID parses a 64-character hex event ID.
func ID(s string) (nostr.ID, error) {
	if err := check("event id", s); err != nil {
		return nostr.ID{}, err
	}
	return nostr.IDFromHex(s)
}

// MustID is ID for trusted constants; it panics on invalid input.
func MustID(s string) nostr.ID {
	id, err := ID(s)
	if err != nil {
		panic(err)
	}
	return id
}

// PubKey parses a 64-character hex x-only public key and checks that it is a
// valid secp256k1 point.
func PubKey(s string) (nostr.PubKey, error) {
	if err := check("pubkey", s); err != nil {
		return nostr.PubKey{}, err
	}
	return nostr.PubKeyFromHex(s)
}
