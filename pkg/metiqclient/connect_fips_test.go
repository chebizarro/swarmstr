//go:build experimental_fips && linux

package metiqclient

import (
	"context"
	"crypto/ed25519"
	"errors"
	"metiq/internal/nostr/runtime"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const fixturePeer = "npub1sjlh2c3x9w7kjsqg2ay080n2lff2uvt325vpan33ke34rn8l5jcqawh57m"

type countingFIPSSigner struct{ calls int }

func (s *countingFIPSSigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	s.calls++
	return nil, errors.New("unexpected signer use")
}
func (s *countingFIPSSigner) Sign(context.Context, []byte) ([]byte, error) {
	s.calls++
	return nil, errors.New("unexpected signer use")
}

func TestFIPSGatewayRejectsDerivationMismatch(t *testing.T) {
	var dials, credentials, lookups int
	signer := new(countingFIPSSigner)
	_, err := dialFIPS(t.Context(), Options{
		Credentials:  func(context.Context) (Credentials, error) { credentials++; return Credentials{}, nil },
		DeviceSigner: signer,
	}, fixturePeer, func(_ context.Context, network, name string) ([]net.IP, error) {
		lookups++
		if network != "ip6" || name != fixturePeer+".fips" {
			t.Fatalf("lookup %s %s", network, name)
		}
		return []net.IP{net.ParseIP("fd00::bad")}, nil
	}, func(context.Context, string, net.IP) (net.Conn, error) {
		dials++
		return nil, errors.New("unexpected TCP dial")
	})
	if err == nil || !strings.Contains(err.Error(), "expected") || lookups != 1 || dials != 0 || credentials != 0 || signer.calls != 0 {
		t.Fatalf("err=%v lookups=%d TCP=%d credentials=%d signer=%d", err, lookups, dials, credentials, signer.calls)
	}
}

func fixtureLookup(ctx context.Context, _, _ string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("fd69:e08d:65cc:3a6b:9c2c:2ac4:bd40:5e4b")}, nil
}

func TestFIPSGatewayNoProxyOrRedirect(t *testing.T) {
	// The configured proxy must not replace the pinned IPv6 socket, even with
	// an IPv6 authority. The fake socket returns an HTTP redirect for the test.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	requests := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		http.Redirect(w, r, "http://elsewhere.invalid/redirect", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	_, err := dialFIPS(t.Context(), Options{}, fixturePeer, fixtureLookup, func(ctx context.Context, iface string, ip net.IP) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	})
	if err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("dial: %v", err)
	}
	if len(requests) != 1 || <-requests != "/ws" {
		t.Fatal("expected exactly one upgrade at /ws")
	}
}

func TestFIPSGatewayRejectsMissingOrNonTUNAdapter(t *testing.T) {
	for _, iface := range []string{"not_a_fips_tun", "lo"} {
		_, err := dialFIPS(t.Context(), Options{FIPSInterface: iface}, fixturePeer, fixtureLookup, runtime.DialFIPSGatewayTCP)
		if err == nil || !strings.Contains(err.Error(), "FIPS gateway") {
			t.Fatalf("%s: %v", iface, err)
		}
	}
}

func TestFIPSGatewayCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := dialFIPS(ctx, Options{}, fixturePeer, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
