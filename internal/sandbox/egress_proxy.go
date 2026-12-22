package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"metiq/internal/netpolicy"
)

type egressResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type sandboxEgressProxy struct {
	policy   netpolicy.NormalizedPolicy
	token    string
	listener net.Listener
	server   *http.Server
	resolver egressResolver
	dialer   func(context.Context, string, string) (net.Conn, error)
}

func startSandboxEgressProxy(cfg Config) (*sandboxEgressProxy, error) {
	policy, err := netpolicy.NormalizePolicy(netpolicy.Policy{
		AllowedDomains: cfg.AllowedDomains,
		AllowedCIDRs:   cfg.AllowedCIDRs,
	})
	if err != nil {
		return nil, fmt.Errorf("normalize sandbox egress policy: %w", err)
	}
	token, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate sandbox proxy credential: %w", err)
	}
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		return nil, fmt.Errorf("listen for sandbox egress proxy: %w", err)
	}
	p := &sandboxEgressProxy{
		policy:   policy,
		token:    token,
		listener: listener,
		resolver: net.DefaultResolver,
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}
	p.dialer = dialer.DialContext
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

func (p *sandboxEgressProxy) port() int {
	return p.listener.Addr().(*net.TCPAddr).Port
}

func (p *sandboxEgressProxy) endpoint(host string, port int) string {
	return fmt.Sprintf("http://metiq:%s@%s:%d", p.token, host, port)
}

func (p *sandboxEgressProxy) close() {
	if p == nil || p.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = p.server.Shutdown(ctx)
}

func (p *sandboxEgressProxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !p.authenticated(req.Header.Get("Proxy-Authorization")) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="metiq-sandbox"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if req.Method == http.MethodConnect {
		p.serveConnect(w, req)
		return
	}
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		http.Error(w, "sandbox proxy supports only HTTP and HTTPS", http.StatusBadRequest)
		return
	}

	out := req.Clone(req.Context())
	out.RequestURI = ""
	out.Header = req.Header.Clone()
	out.Header.Del("Proxy-Authorization")
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dialAuthorized,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "egress denied: "+err.Error(), http.StatusForbidden)
		return
	}
	defer resp.Body.Close()
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *sandboxEgressProxy) serveConnect(w http.ResponseWriter, req *http.Request) {
	upstream, err := p.dialAuthorized(req.Context(), "tcp", req.Host)
	if err != nil {
		http.Error(w, "egress denied: "+err.Error(), http.StatusForbidden)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "proxy tunneling unsupported", http.StatusInternalServerError)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go proxyCopy(upstream, client)
	go proxyCopy(client, upstream)
}

func proxyCopy(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = src.Close()
}

func (p *sandboxEgressProxy) authenticated(header string) bool {
	const prefix = "Basic "
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(header, prefix)))
	if err != nil {
		return false
	}
	want := []byte("metiq:" + p.token)
	return len(decoded) == len(want) && subtle.ConstantTimeCompare(decoded, want) == 1
}

func (p *sandboxEgressProxy) dialAuthorized(ctx context.Context, network, address string) (net.Conn, error) {
	pinned, err := p.authorizeTarget(ctx, address)
	if err != nil {
		return nil, err
	}
	return p.dialer(ctx, network, pinned)
}

func (p *sandboxEgressProxy) authorizeTarget(ctx context.Context, address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("invalid egress target %q", address)
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || port == "" {
		return "", fmt.Errorf("invalid egress target %q", address)
	}

	domainAllowed := p.policy.Allows(host)
	var addresses []netip.Addr
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		addresses = []netip.Addr{ip.Unmap()}
	} else {
		addresses, err = p.resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return "", fmt.Errorf("resolve egress target %q: %w", host, err)
		}
	}
	if len(addresses) == 0 {
		return "", fmt.Errorf("egress target %q resolved to no addresses", host)
	}

	// Reject mixed/private answers rather than permitting DNS rebinding to a
	// daemon-local or RFC1918 service after policy evaluation.
	for _, address := range addresses {
		if netpolicy.IsBlockedIP(address.Unmap().String()) {
			return "", fmt.Errorf("egress target %q resolved to blocked address", host)
		}
	}
	for _, address := range addresses {
		address = address.Unmap()
		if domainAllowed || p.policy.Allows(address.String()) {
			return net.JoinHostPort(address.String(), port), nil
		}
	}
	return "", fmt.Errorf("egress target %q is not in the domain/CIDR allowlist", host)
}

const (
	dockerEgressRelayAlias = "metiq-egress-proxy"
	dockerEgressRelayPort  = 18080
	dockerEgressRelayImage = "alpine:3@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e"
	dockerEgressOwnerLabel = "metiq.sandbox.owner"
)

// Owner values identify a process on this Docker client host. A process
// with a reused PID is treated as live; uncertainty must not stop a sandbox.
var dockerEgressOwnerPrefix = func() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return ""
	}
	return fmt.Sprintf("%s/%d/", host, os.Getuid())
}()

var dockerEgressOwnerArg = "--label=" + dockerEgressOwnerLabel + "=" + dockerEgressOwnerPrefix + strconv.Itoa(os.Getpid())

func collectOrphanedDockerEgress(ctx context.Context) error {
	if dockerEgressOwnerPrefix == "" {
		return nil
	}
	var errs []error
	for _, kind := range []string{"container", "network"} {
		args := []string{kind, "ls", "--no-trunc", "--filter=label=" + dockerEgressOwnerLabel,
			`--format={{.ID}} {{.Label "` + dockerEgressOwnerLabel + `"}}`}
		if kind == "container" {
			args = append(args, "--all")
		}
		output, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			errs = append(errs, fmt.Errorf("list egress %ss: %w", kind, err))
			continue
		}
		for _, line := range strings.Split(string(output), "\n") {
			id, owner, _ := strings.Cut(line, " ")
			pidText, local := strings.CutPrefix(owner, dockerEgressOwnerPrefix)
			pid, err := strconv.Atoi(pidText)
			if id == "" || !local || err != nil || pid <= 0 {
				continue
			}
			proc, err := os.FindProcess(pid)
			if err == nil {
				err = proc.Signal(syscall.Signal(0))
				_ = proc.Release()
			}
			if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
				continue
			}
			args := []string{kind, "rm"}
			if kind == "container" {
				args = append(args, "--force")
			}
			if output, err := exec.CommandContext(ctx, "docker", append(args, id)...).CombinedOutput(); err != nil {
				errs = append(errs, fmt.Errorf("remove egress %s %s: %w: %s", kind, id, err, strings.TrimSpace(string(output))))
			}
		}
	}
	return errors.Join(errs...)
}

// startDockerEgressRelay places a fixed-command relay on the internal sandbox
// network. Only this trusted sidecar receives the host-gateway mapping; the
// untrusted workload can reach the authenticated policy proxy by alias but has
// no host mapping of its own.
func startDockerEgressRelay(ctx context.Context, network string, upstreamPort int) (func(), error) {
	suffix, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	name := "metiq-egress-relay-" + suffix
	forward := fmt.Sprintf("while true; do nc -l -p %d -e nc host.docker.internal %d; done", dockerEgressRelayPort, upstreamPort)
	args := []string{
		"run", "--detach", "--rm", "--name=" + name, dockerEgressOwnerArg,
		"--network=" + network, "--network-alias=" + dockerEgressRelayAlias,
		"--add-host=host.docker.internal:host-gateway",
		"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--pids-limit=32", "--user=65532:65532",
		dockerEgressRelayImage, "sh", "-c", forward,
	}
	if output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("start sandbox egress relay: %w: %s", err, strings.TrimSpace(string(output)))
	}
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = exec.CommandContext(cleanupCtx, "docker", "rm", "--force", name).CombinedOutput()
	}
	return cleanup, nil
}

func createInternalDockerNetwork(ctx context.Context) (string, func(), error) {
	suffix, err := randomHex(8)
	if err != nil {
		return "", nil, err
	}
	name := "metiq-egress-" + suffix
	if output, err := exec.CommandContext(ctx, "docker", "network", "create", "--driver=bridge", "--internal", dockerEgressOwnerArg, name).CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("create internal sandbox network: %w: %s", err, strings.TrimSpace(string(output)))
	}
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = exec.CommandContext(cleanupCtx, "docker", "network", "rm", name).CombinedOutput()
	}
	return name, cleanup, nil
}

func randomHex(bytesLen int) (string, error) {
	data := make([]byte, bytesLen)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}
