package nipab

import (
	"bytes"
	"strings"
	"testing"

	"fiatjaf.com/nostr"
)

func TestInvitation(t *testing.T) {
	i := Invitation{PublicKey: nostr.KeyOne.Public(), Secret: [32]byte{1: 2}, Relays: []string{pairingRelay, "ws://127.0.0.1:8080", "wss://backup.example/path?x=y"}}
	defer i.Clear()
	uri, err := i.URI()
	requireErr(t, err, nil)
	for _, valid := range []string{uri, strings.TrimSuffix(uri, "&v=1"), uri + "&future=value"} {
		parsed, err := ParseURI(valid)
		requireErr(t, err, nil)
		built, err := parsed.URI()
		requireErr(t, err, nil)
		if built != uri {
			t.Fatal("URI round trip changed the invitation")
		}
		parsed.Clear()
		if parsed.Secret != [32]byte{} {
			t.Fatal("invitation not wiped")
		}
	}
	requireBad := func(raw string, want error) {
		t.Helper()
		p, err := ParseURI(raw)
		requireErr(t, err, want)
		if p.Secret != [32]byte{} {
			t.Fatal("invalid URI returned a secret")
		}
	}
	requireBad(strings.Replace(uri, "&v=1", "&v=2", 1), ErrVersion)
	requireBad(uri+"&v=1", ErrURI)
	requireBad(uri+"&relay=wss%3A%2F%2Ffourth.example", ErrURI)
	requireBad(uri+"&secret="+strings.Repeat("1", 64), ErrURI)
	requireBad(strings.Replace(uri, i.PublicKey.Hex(), strings.ToUpper(i.PublicKey.Hex()), 1), ErrURI)
	requireBad(strings.Replace(uri, i.PublicKey.Hex(), strings.Repeat("f", 64), 1), ErrURI)
	requireBad(strings.Replace(uri, "02000000", "00000000", 1), ErrURI)
	requireBad(strings.Replace(uri, "ws%3A", "http%3A", 1), ErrURI)
	requireBad(uri+"#fragment", ErrURI)
	requireBad(uri+"&invalid=%XX", ErrURI)
	requireBad(uri+"&x="+strings.Repeat("A", MaxURIChars-len(uri)-2), ErrURI)
	i.Relays = []string{"wss://relay.example/" + strings.Repeat("x", MaxURIChars)}
	_, err = i.URI()
	requireErr(t, err, ErrURI)
	i.Relays = nil
	_, err = i.URI()
	requireErr(t, err, ErrURI)
}

func TestCustomPayloadBoundsAndShape(t *testing.T) {
	sample := profile(t)
	valid := append(bytes.Clone(sample), bytes.Repeat([]byte{' '}, MaxPayloadBytes-len(sample))...)
	pristine := bytes.Clone(valid)
	requireErr(t, ValidatePayload(valid), nil)
	if !bytes.Equal(valid, pristine) {
		t.Fatal("validation mutated caller's payload")
	}
	requireErr(t, ValidatePayload(append(valid, ' ')), ErrPayload)
	requireErr(t, ValidatePayload(append(bytes.Clone(sample), '\v')), ErrPayload)
	for _, bad := range [][]byte{
		bytes.ReplaceAll(sample, []byte(Application), []byte("invalid.app")),
		bytes.ReplaceAll(sample, []byte(`"version":1`), []byte(`"version":1,"version":1`)),
		bytes.ReplaceAll(sample, []byte(`"version":1`), []byte(`"version":2`)),
		bytes.ReplaceAll(sample, []byte(`"agent":`), []byte(`"extra":true,"agent":`)),
		bytes.ReplaceAll(sample, []byte(`"agent":`), []byte(`"nsec":`)),
		bytes.ReplaceAll(sample, []byte(`"relays":["wss://memory.example/"]`), []byte(`"relays":null`)),
		bytes.ReplaceAll(sample, []byte(`wss://memory.example/`), []byte(`ws://memory.example/`)),
		bytes.ReplaceAll(sample, []byte(`ncryptsec1`), []byte(`nsec1`)),
	} {
		requireErr(t, ValidatePayload(bad), ErrPayload)
	}
	requireErr(t, ValidatePayload(bytes.ReplaceAll(sample, []byte(`wss://memory.example/`), []byte(`ws://[::1]:9999/`))), nil)
}
