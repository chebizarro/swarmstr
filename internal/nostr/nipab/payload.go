package nipab

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	"github.com/btcsuite/btcd/btcutil/bech32"
	"github.com/mailru/easyjson/jlexer"
	"metiq/internal/nostr/nostrhex"
)

const Application = "com.metiq.memory-sync"
const MaxPayloadBytes = 4095

var ErrPayload = errors.New("invalid Metiq memory-sync pairing payload")

// ValidatePayload checks the NIP-CAS-0012 custom string's wire shape. The
// importing application must separately check the expected identity, decrypt
// NIP-49 with local KDF bounds, check the derived agent key and store it.
func ValidatePayload(raw []byte) error {
	if len(raw) > MaxPayloadBytes {
		return ErrPayload
	}
	// The lexer can borrow bytes from the input; keep validation read-only
	// for the caller and wipe the scratch copy after checking the fields.
	scratch := bytes.Clone(raw)
	defer clear(scratch)
	outer := object(scratch)
	if len(outer) != 3 || string(outer["version"]) != "1" || !stringIs(outer["app"], Application) {
		return ErrPayload
	}
	data := object(outer["data"])
	if len(data) != 4 {
		return ErrPayload
	}
	for _, name := range []string{"agent", "owner"} {
		b := unquote(data[name])
		ok := canonicalHex(string(b), 32)
		pk, err := nostrhex.PubKey(string(b))
		clear(b)
		if !ok || err != nil || pk == nostr.ZeroPK {
			return ErrPayload
		}
	}
	var relays []string
	if json.Unmarshal(data["relays"], &relays) != nil || relays == nil {
		return ErrPayload
	}
	for _, relay := range relays {
		u, ok := relayURL(relay)
		if !ok {
			return ErrPayload
		}
		if u.Scheme == "ws" && !strings.EqualFold(u.Hostname(), "localhost") {
			addr, err := netip.ParseAddr(u.Hostname())
			if err != nil || !addr.Unmap().IsLoopback() {
				return ErrPayload
			}
		}
	}
	enc := unquote(data["ncryptsec"])
	defer clear(enc)
	// Check Bech32 and the fixed NIP-49 envelope without running an untrusted KDF.
	hrp, words, err := bech32.DecodeNoLimit(string(enc))
	defer clear(words)
	if err != nil || hrp != "ncryptsec" {
		return ErrPayload
	}
	binary, err := bech32.ConvertBits(words, 5, 8, false)
	defer clear(binary)
	if err != nil || len(binary) != 91 || binary[0] != 2 {
		return ErrPayload
	}
	return nil
}

// object returns views, not copies, of JSON values. Callers own raw and
// wipe it if sensitive. The lexer is only used after syntax validation.
func object(raw []byte) map[string][]byte { return fields(raw, "") }

func fields(raw []byte, only string) map[string][]byte {
	raw = bytes.Trim(raw, " \t\r\n")
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) || !json.Valid(raw) {
		return nil
	}
	l := jlexer.Lexer{Data: raw}
	l.Delim('{')
	values := make(map[string][]byte)
	seen := make(map[string]struct{})
	for l.Ok() && !l.IsDelim('}') {
		k := l.String()
		l.WantColon()
		if _, dup := seen[k]; dup {
			return nil
		}
		seen[k] = struct{}{}
		if only == "" || only == k {
			values[k] = l.Raw()
		} else {
			l.SkipRecursive()
		}
		l.WantComma()
	}
	l.Delim('}')
	if !l.Ok() {
		return nil
	}
	return values
}

// unquote may alias its input or return a newly unescaped buffer. The caller
// must clear it after use, and must not still need the quoted input then.
func unquote(raw []byte) []byte {
	if len(raw) == 0 || raw[0] != '"' {
		return nil
	}
	l := jlexer.Lexer{Data: raw}
	return l.UnsafeBytes()
}

func stringIs(raw []byte, expected string) bool {
	b := unquote(raw)
	defer clear(b)
	return string(b) == expected
}

func payloadMessage(raw []byte) []byte {
	// A validated UTF-8 JSON document can only need outer quotes, backslashes
	// and the four whitespace characters escaped. Allocate once to avoid
	// leaving copies of the plaintext behind when a buffer grows.
	b := make([]byte, 0, 2*len(raw)+64)
	b = append(b, `{"type":"payload","payload_type":"custom","payload":"`...)
	for _, c := range raw {
		switch c {
		case '"', '\\':
			b = append(b, '\\', c)
		case '\r':
			b = append(b, '\\', 'r')
		case '\n':
			b = append(b, '\\', 'n')
		case '\t':
			b = append(b, '\\', 't')
		default:
			b = append(b, c)
		}
	}
	return append(b, '"', '}')
}
