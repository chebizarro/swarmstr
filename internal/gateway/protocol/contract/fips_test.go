package contract_test

import (
	"encoding/json"
	"testing"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"metiq/internal/gateway/protocol/contractfixture"
	nostruntime "metiq/internal/nostr/runtime"
)

func TestFIPSDerivationVectors(t *testing.T) {
	raw, err := contractfixture.Read("vectors/fips_derivation.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Npub, PublicKeyHex, IPv6 string }
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("FIPS vectors: %v", err)
	}
	for _, v := range cases {
		prefix, val, err := nip19.Decode(v.Npub)
		pk, ok := val.(nostr.PubKey)
		if err != nil || prefix != "npub" || !ok || pk.Hex() != v.PublicKeyHex {
			t.Fatalf("bad npub %s: %v", v.Npub, err)
		}
		addr, err := nostruntime.FIPSIPv6FromPubkey(pk.Hex())
		if err != nil || addr.String() != v.IPv6 {
			t.Fatalf("%s: got %v, %v; expected %s", v.Npub, addr, err, v.IPv6)
		}
	}
}
