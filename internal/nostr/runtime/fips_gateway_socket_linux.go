//go:build experimental_fips && linux

package runtime

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// fipsGatewaySocketControl refuses ordinary interfaces, including loopback.
// The configured TUN, sidecar and host network administration are trusted.
func fipsGatewaySocketControl(name string, localIP net.IP) (func(string, string, syscall.RawConn) error, error) {
	if name == "" || filepath.Base(name) != name || name == "." || name == ".." {
		return nil, fmt.Errorf("FIPS gateway: a TUN interface name is required")
	}
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, fmt.Errorf("FIPS gateway adapter: %w", err)
	}
	flags, err := os.ReadFile(filepath.Join("/sys/class/net", name, "tun_flags"))
	if err != nil {
		return nil, fmt.Errorf("FIPS gateway: verify TUN %q: %w", name, err)
	}
	tunFlags, err := strconv.ParseUint(strings.TrimSpace(string(flags)), 0, 32)
	if err != nil || tunFlags&(unix.IFF_TUN|unix.IFF_TAP) != unix.IFF_TUN || iface.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("FIPS gateway: %q is not an active TUN", name)
	}
	if localIP != nil {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("FIPS gateway: verify local adapter address: %w", err)
		}
		found := false
		for _, addr := range addrs {
			if ip, ok := addr.(*net.IPNet); ok && ip.IP.Equal(localIP) {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("FIPS gateway: %s is not assigned to %q", localIP, name)
		}
	}
	return func(_, _ string, conn syscall.RawConn) error {
		var bindErr error
		if err := conn.Control(func(fd uintptr) { bindErr = unix.BindToDevice(int(fd), name) }); err != nil {
			return err
		}
		if bindErr != nil {
			return fmt.Errorf("FIPS gateway: bind socket to %q: %w", name, bindErr)
		}
		return nil
	}, nil
}

func ListenFIPSGateway(ctx context.Context, iface string, ip net.IP) (net.Listener, error) {
	if len(ip) != net.IPv6len || ip[0] != 0xfd {
		return nil, fmt.Errorf("FIPS gateway: exact local FIPS IPv6 required")
	}
	control, err := fipsGatewaySocketControl(iface, ip)
	if err != nil {
		return nil, err
	}
	lc := net.ListenConfig{Control: control}
	return lc.Listen(ctx, "tcp6", net.JoinHostPort(ip.String(), FIPSGatewayPort))
}

// FIPSGatewayAdapter derives the local source address from the sidecar's
// reported identity. Both directions must verify this address on its TUN.
func FIPSGatewayAdapter(status FIPSStatusSummary) (net.IP, error) {
	if status.IPv6Adapter != FIPSAdapterAvailable || status.TUNState != "active" || status.TUNName == "" {
		return nil, fmt.Errorf("FIPS gateway: no active sidecar TUN (%s)", status.IPv6Adapter)
	}
	pk, err := ParsePubKey(status.Npub)
	if err != nil {
		return nil, fmt.Errorf("FIPS gateway: invalid local sidecar identity: %w", err)
	}
	return FIPSIPv6FromPubkey(pk.Hex())
}

func DialFIPSGatewayTCP(ctx context.Context, expectedInterface string, ip net.IP) (net.Conn, error) {
	if len(ip) != net.IPv6len || ip[0] != 0xfd {
		return nil, fmt.Errorf("FIPS gateway: exact peer FIPS IPv6 required")
	}
	client, err := NewFIPSControlClient(FIPSControlClientOptions{})
	if err != nil {
		return nil, err
	}
	status, err := client.ShowStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("FIPS gateway: read local sidecar status: %w", err)
	}
	localIP, err := FIPSGatewayAdapter(status)
	if err != nil {
		return nil, err
	}
	if expectedInterface != "" && expectedInterface != status.TUNName {
		return nil, fmt.Errorf("FIPS gateway: expected sidecar TUN %q, got %q", expectedInterface, status.TUNName)
	}
	control, err := fipsGatewaySocketControl(status.TUNName, localIP)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Control: control, LocalAddr: &net.TCPAddr{IP: localIP}}
	return d.DialContext(ctx, "tcp6", net.JoinHostPort(ip.String(), FIPSGatewayPort))
}
