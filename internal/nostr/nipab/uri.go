// Package nipab implements the NIP-AB v1 ceremony for the NIP-CAS-0012
// Metiq memory-sync custom payload. It does not dial relays or store keys.
package nipab

import (
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"metiq/internal/nostr/nostrhex"
)

const MaxURIChars = 2048

var (
	ErrURI     = errors.New("invalid pairing URI")
	ErrVersion = errors.New("unsupported pairing version; update the application")
)

// Invitation contains only the ephemeral public key, QR secret and relay list.
// Its owner must call Clear when done and must not log the invitation or URI.
type Invitation struct {
	PublicKey nostr.PubKey
	Secret    [32]byte
	Relays    []string
}

func (i *Invitation) Clear() { clear(i.Secret[:]) }

func (i *Invitation) URI() (string, error) {
	if err := i.validate(); err != nil {
		return "", err
	}
	q := url.Values{"v": {"1"}, "secret": {hex.EncodeToString(i.Secret[:])}, "relay": i.Relays}
	raw := "nostrpair://" + i.PublicKey.Hex() + "?" + q.Encode()
	if len(raw) > MaxURIChars {
		return "", ErrURI
	}
	return raw, nil
}

func ParseURI(raw string) (Invitation, error) {
	if !strings.HasPrefix(raw, "nostrpair://") || !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > MaxURIChars || strings.Contains(raw, "#") {
		return Invitation{}, ErrURI
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Path != "" || u.Opaque != "" || !canonicalHex(u.Host, 32) {
		return Invitation{}, ErrURI
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["secret"]) != 1 || !canonicalHex(q.Get("secret"), 32) || len(q["v"]) > 1 {
		return Invitation{}, ErrURI
	}
	if q.Has("v") && q.Get("v") != "1" {
		return Invitation{}, ErrVersion
	}
	pk, err := nostrhex.PubKey(u.Host)
	if err != nil {
		return Invitation{}, ErrURI
	}
	i := Invitation{PublicKey: pk, Relays: q["relay"]}
	_, _ = hex.Decode(i.Secret[:], []byte(q.Get("secret")))
	if err := i.validate(); err != nil {
		i.Clear()
		return Invitation{}, err
	}
	return i, nil
}

func (i *Invitation) validate() error {
	if i.Secret == [32]byte{} || !validPub(i.PublicKey) || len(i.Relays) < 1 || len(i.Relays) > 3 {
		return ErrURI
	}
	for _, r := range i.Relays {
		if _, ok := relayURL(r); !ok {
			return ErrURI
		}
	}
	return nil
}

func validPub(pk nostr.PubKey) bool {
	_, err := schnorr.ParsePubKey(pk[:])
	return pk != nostr.ZeroPK && err == nil
}

func canonicalHex(s string, size int) bool {
	if len(s) != size*2 {
		return false
	}
	for j := range len(s) {
		c := s[j]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func relayURL(raw string) (*url.URL, bool) {
	if !(strings.HasPrefix(raw, "wss://") || strings.HasPrefix(raw, "ws://")) || strings.Contains(raw, "#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return nil, false
	}
	return u, true
}
