//go:build experimental_fips

package runtime

import (
	"context"
	"fmt"
	"net"

	"fiatjaf.com/nostr/nip19"
)

const FIPSGatewayPort = "1339"

// ResolveFIPSPeer primes the sidecar's identity mapping via DNS, but returns
// only the address derived from the expected peer, never an alternate answer.
func ResolveFIPSPeer(ctx context.Context, peer string, lookup func(context.Context, string, string) ([]net.IP, error)) (string, net.IP, error) {
	pk, err := ParsePubKey(peer)
	if err != nil {
		return "", nil, fmt.Errorf("parse pubkey: %w", err)
	}
	ip, err := FIPSIPv6FromPubkey(pk.Hex())
	if err != nil {
		return "", nil, fmt.Errorf("derive expected IPv6: %w", err)
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIP
	}
	name := nip19.EncodeNpub(pk) + ".fips"
	answers, err := lookup(ctx, "ip6", name)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %s: %w", name, err)
	}
	for _, answer := range answers {
		if answer.Equal(ip) {
			return pk.Hex(), ip, nil
		}
	}
	return "", nil, fmt.Errorf("resolve %s: expected %s, got %v", name, ip, answers)
}
