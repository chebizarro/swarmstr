//go:build experimental_fips && linux

package metiqclient

import (
	"context"
	"fmt"
	"net"
	"net/http"

	"github.com/coder/websocket"

	"metiq/internal/nostr/runtime"
)

// DialFIPS establishes a v4 gateway connection over the configured local
// FIPS TUN (FIPSInterface, default fips0). expectedPeer must be trusted by the
// caller, independently of DNS. It does not grant any gateway privileges.
func DialFIPS(ctx context.Context, opts Options, expectedPeer string) (*Client, error) {
	return dialFIPS(ctx, opts, expectedPeer, nil, runtime.DialFIPSGatewayTCP)
}

func dialFIPS(ctx context.Context, opts Options, expectedPeer string,
	lookup func(context.Context, string, string) ([]net.IP, error),
	dial func(context.Context, string, net.IP) (net.Conn, error),
) (*Client, error) {
	if opts.Endpoint != "" {
		return nil, fmt.Errorf("FIPS gateway: Endpoint must be empty")
	}
	if (opts.MinProtocol != 0 || opts.MaxProtocol != 0) && (opts.MinProtocol != 4 || opts.MaxProtocol != 4) {
		return nil, fmt.Errorf("FIPS gateway requires protocol v4")
	}
	opts.MinProtocol, opts.MaxProtocol = 4, 4
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, ip, err := runtime.ResolveFIPSPeer(ctx, expectedPeer, lookup)
	if err != nil {
		return nil, err
	}
	iface := opts.FIPSInterface
	if iface == "" {
		iface = "fips0"
	}
	authority := net.JoinHostPort(ip.String(), runtime.FIPSGatewayPort)
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != authority {
				return nil, fmt.Errorf("FIPS gateway: unexpected dial target %s %s", network, addr)
			}
			return dial(ctx, iface, ip)
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return fmt.Errorf("FIPS gateway: redirects are disabled")
	}}
	opts.Endpoint = "ws://" + authority + "/ws"
	return dialGateway(ctx, opts, &websocket.DialOptions{HTTPClient: client})
}
