package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"metiq/internal/config"
	"metiq/internal/gateway/protocol"
	"metiq/internal/installlayout"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/pkg/metiqclient"
)

// metiq onboard drives metiqd's loopback-only first-run setup.* protocol
// (docs/security/pre-identity-onboarding.md): it launches metiqd without an
// identity, reads the one-time setup token from the daemon's own output,
// walks the operator through identity → relays/workspace/provider/advert →
// verification → activation, then optionally registers the OS service.

const (
	firstRunTokenMarker   = "METIQ FIRST-RUN SETUP TOKEN: "
	firstRunGatewayMarker = "Metiq first-run onboarding gateway: "
	firstRunStartupLimit  = 60 * time.Second
)

type onboardOptions struct {
	bootstrap, config, metiqd, setupToken, wsURL, wsToken string
	noService, serviceYes                                 bool
}

// errSetupNotAdmitted marks failures before the token was accepted, where a
// "resume with this token" hint would be wrong.
var errSetupNotAdmitted = errors.New("onboarding gateway rejected the session")

type setupCaller interface {
	Call(ctx context.Context, method string, params any) (json.RawMessage, error)
}

func runInteractiveSetup(args []string) error {
	fs := flag.NewFlagSet("onboard", flag.ContinueOnError)
	var o onboardOptions
	fs.StringVar(&o.bootstrap, "bootstrap", "", "bootstrap config path (default ~/.metiq/bootstrap.json)")
	fs.StringVar(&o.bootstrap, "path", "", "alias for --bootstrap")
	fs.StringVar(&o.config, "config", "", "live config path (default ~/.metiq/config.json)")
	fs.StringVar(&o.metiqd, "metiqd", "", "metiqd binary (default: sibling of metiq, then PATH)")
	fs.StringVar(&o.setupToken, "setup-token", "", "resume an interrupted onboarding with its setup token")
	fs.StringVar(&o.wsURL, "ws-url", "", "attach to an already running first-run gateway instead of launching metiqd")
	fs.StringVar(&o.wsToken, "ws-token", "", "gateway token for --ws-url")
	fs.BoolVar(&o.noService, "no-service", false, "do not offer to install the metiqd OS service")
	fs.BoolVar(&o.serviceYes, "install-service", false, "install and start the metiqd OS service without asking")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var err error
	if o.bootstrap, o.config, err = resolveOnboardPaths(o.bootstrap, o.config); err != nil {
		return err
	}
	// SIGHUP covers a closed terminal; without it the first-run metiqd child
	// would be orphaned.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	p := newPrompter(os.Stdin, os.Stdout)
	p.ctx = ctx
	return runOnboard(ctx, p, o)
}

func resolveOnboardPaths(bootstrap, cfg string) (string, string, error) {
	var err error
	if strings.TrimSpace(bootstrap) == "" {
		if bootstrap, err = config.DefaultBootstrapPath(); err != nil {
			return "", "", err
		}
	}
	if strings.TrimSpace(cfg) == "" {
		if cfg, err = config.DefaultConfigPath(); err != nil {
			return "", "", err
		}
	}
	return filepath.Clean(bootstrap), filepath.Clean(cfg), nil
}

func runOnboard(ctx context.Context, p *prompter, o onboardOptions) error {
	fmt.Fprintln(p.out, "Metiq onboarding")
	fmt.Fprintf(p.out, "  bootstrap: %s\n  config:    %s\n\n", o.bootstrap, o.config)
	onboarded, err := bootstrapHasIdentity(o.bootstrap)
	if err != nil {
		return err
	}
	if onboarded {
		fmt.Fprintln(p.out, "This bootstrap already has a Nostr identity; skipping identity setup.")
	} else {
		if err := onboardFirstRun(ctx, p, o); err != nil {
			return err
		}
	}
	if err := offerDaemonService(p, o); err != nil {
		return err
	}
	fmt.Fprintf(p.out, "\nTo pair metiq-desktop, choose the daemon's bootstrap file:\n  %s\n", o.bootstrap)
	return nil
}

func bootstrapHasIdentity(path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var bs config.BootstrapConfig
	if err := json.Unmarshal(raw, &bs); err != nil {
		return false, fmt.Errorf("parse bootstrap %s: %w", path, err)
	}
	return strings.TrimSpace(bs.PrivateKey) != "" || strings.TrimSpace(bs.SignerURL) != "", nil
}

func onboardFirstRun(ctx context.Context, p *prompter, o onboardOptions) error {
	token := strings.TrimSpace(o.setupToken)
	wsURL, wsToken := strings.TrimSpace(o.wsURL), strings.TrimSpace(o.wsToken)
	var daemon *firstRunDaemon
	if wsURL == "" {
		statePath := o.bootstrap + ".onboarding.json"
		if _, err := os.Stat(statePath); err == nil && token == "" {
			return fmt.Errorf("an interrupted onboarding exists at %s; rerun with --setup-token <token> to resume, or remove that file to start over", statePath)
		}
		bin, err := resolveMetiqdBinary(o.metiqd)
		if err != nil {
			return err
		}
		fmt.Fprintf(p.out, "Starting metiqd in first-run onboarding mode (log: %s)…\n", onboardLogPath(o.bootstrap))
		daemon, err = startFirstRunDaemon(ctx, bin, o.bootstrap, o.config, token == "", p.out)
		if err != nil {
			if daemon != nil && daemon.setupToken != "" {
				printResumeHint(p, daemon.setupToken, o)
			}
			return err
		}
		defer daemon.Stop()
		wsURL, wsToken = daemon.wsURL, daemon.gatewayToken
		if token == "" {
			token = daemon.setupToken
		}
	}
	if token == "" {
		return fmt.Errorf("setup token required: pass --setup-token")
	}
	client, err := dialSetupGateway(ctx, wsURL, wsToken)
	if err != nil {
		if daemon != nil && token != "" {
			printResumeHint(p, token, o)
		}
		return err
	}
	defer client.Close()
	if err := onboardWizard(ctx, p, client, token, o); err != nil {
		if !errors.Is(err, errSetupNotAdmitted) {
			printResumeHint(p, token, o)
		}
		return err
	}
	if daemon != nil {
		daemon.Stop()
	}
	return nil
}

func printResumeHint(p *prompter, token string, o onboardOptions) {
	fmt.Fprintf(p.out, "\nOnboarding did not finish. Resume later with:\n  metiq onboard --bootstrap %s --config %s --setup-token %s\n", o.bootstrap, o.config, token)
}

func onboardWizard(ctx context.Context, p *prompter, c setupCaller, token string, o onboardOptions) error {
	tok := map[string]any{"setup_token": token}
	var detect struct {
		Phase    string `json:"phase"`
		Sealed   bool   `json:"sealed"`
		Identity *struct {
			Mode      string `json:"mode"`
			PublicKey string `json:"public_key"`
		} `json:"identity"`
		Prepared    bool `json:"prepared"`
		CanActivate bool `json:"can_activate"`
	}
	if err := setupCall(ctx, c, "setup.detect", tok, &detect); err != nil {
		return fmt.Errorf("%w: %v", errSetupNotAdmitted, err)
	}
	if detect.Sealed {
		return fmt.Errorf("onboarding is already sealed for this bootstrap")
	}
	if detect.Identity != nil {
		fmt.Fprintf(p.out, "Identity already provisioned (%s): %s\n", detect.Identity.Mode, detect.Identity.PublicKey)
	} else if err := onboardIdentity(ctx, p, c, token); err != nil {
		return err
	}
	if !detect.CanActivate {
		if err := onboardPrepareAndVerify(ctx, p, c, token); err != nil {
			return err
		}
	}
	var activated struct {
		Activated bool   `json:"activated"`
		PublicKey string `json:"public_key"`
	}
	if err := setupCall(ctx, c, "setup.activate", tok, &activated); err != nil {
		return err
	}
	if !activated.Activated {
		return fmt.Errorf("setup.activate did not report activation")
	}
	fmt.Fprintf(p.out, "\n✓ Metiq activated. Agent public key: %s\n", activated.PublicKey)
	return nil
}

func onboardIdentity(ctx context.Context, p *prompter, c setupCaller, token string) error {
	fmt.Fprintln(p.out, "\nStep 1/3 — Nostr identity")
	fmt.Fprintln(p.out, "  1) generate a new key\n  2) import an existing nsec\n  3) pair a NIP-46 remote signer (bunker://)")
	choice, err := p.ask("Choose", "1")
	if err != nil {
		return err
	}
	req := map[string]any{"setup_token": token}
	switch choice {
	case "1", "generate":
		req["mode"] = "generate"
	case "2", "import", "import_nsec":
		nsec, err := p.secret("nsec")
		if err != nil {
			return err
		}
		req["mode"], req["nsec"] = "import_nsec", nsec
	case "3", "nip46", "bunker":
		url, err := p.require("bunker:// URL")
		if err != nil {
			return err
		}
		req["mode"], req["signer_url"] = "nip46", url
		fmt.Fprintln(p.out, "Waiting for the remote signer: approve the connection in your signer app (Ctrl-C to cancel).")
		fmt.Fprintln(p.out, "NIP-46 progress is written to the metiqd log shown when onboarding started.")
	default:
		return fmt.Errorf("unknown identity choice %q", choice)
	}
	var res struct {
		PublicKey string `json:"public_key"`
		Nsec      string `json:"nsec"`
	}
	if err := setupCall(ctx, c, "setup.auth.start", req, &res); err != nil {
		return err
	}
	fmt.Fprintf(p.out, "Agent public key: %s\n", res.PublicKey)
	if res.Nsec != "" {
		fmt.Fprintf(p.out, "\nBack up this private key now; it is shown only once:\n  %s\n\n", res.Nsec)
		for {
			ok, err := p.confirm("I have stored the nsec somewhere safe", false)
			if err != nil {
				return err
			}
			if ok {
				break
			}
		}
	}
	return nil
}

func onboardPrepareAndVerify(ctx context.Context, p *prompter, c setupCaller, token string) error {
	home, _ := os.UserHomeDir()
	defaultWorkspace := filepath.Join(home, ".metiq", "workspace")
	for {
		fmt.Fprintln(p.out, "\nStep 2/3 — relays, workspace, provider and capability advert")
		req, err := promptPrepare(p, token, defaultWorkspace)
		if err != nil {
			return err
		}
		if err := setupCall(ctx, c, "setup.prepare.start", req, nil); err != nil {
			fmt.Fprintf(p.out, "✗ %v\n", err)
		} else {
			fmt.Fprintln(p.out, "\nStep 3/3 — verifying relays, signer, publication and provider…")
			var v struct {
				Ready  bool `json:"ready"`
				Checks []struct {
					Name    string         `json:"name"`
					OK      bool           `json:"ok"`
					Details map[string]any `json:"details"`
				} `json:"checks"`
			}
			if err := setupCall(ctx, c, "setup.verify", map[string]any{"setup_token": token}, &v); err != nil {
				fmt.Fprintf(p.out, "✗ %v\n", err)
			} else {
				for _, check := range v.Checks {
					mark := "✓"
					if !check.OK {
						mark = "✗"
					}
					fmt.Fprintf(p.out, "  %s %s", mark, check.Name)
					if !check.OK {
						if msg, ok := check.Details["error"]; ok {
							fmt.Fprintf(p.out, ": %v", msg)
						}
					}
					fmt.Fprintln(p.out)
				}
				if v.Ready {
					return nil
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		retry, err := p.confirm("Edit the configuration and try again", true)
		if err != nil {
			return err
		}
		if !retry {
			return fmt.Errorf("verification did not pass")
		}
	}
}

func promptPrepare(p *prompter, token, defaultWorkspace string) (map[string]any, error) {
	read, err := p.list("Read relays (comma-separated wss:// URLs)", "")
	if err != nil {
		return nil, err
	}
	write, err := p.list("Write relays", strings.Join(read, ","))
	if err != nil {
		return nil, err
	}
	workspace, err := p.ask("Workspace directory", defaultWorkspace)
	if err != nil {
		return nil, err
	}
	providerID, err := p.require("Model provider id (e.g. anthropic, openai, openrouter)")
	if err != nil {
		return nil, err
	}
	apiKey, err := p.secret("API key for " + providerID)
	if err != nil {
		return nil, err
	}
	model, err := askOnboardModel(p, providerID)
	if err != nil {
		return nil, err
	}
	provider := map[string]any{"api_key": apiKey, "model": model}
	req := map[string]any{
		"setup_token":   token,
		"read_relays":   read,
		"write_relays":  write,
		"workspace_dir": workspace,
		"providers":     map[string]any{strings.ToLower(providerID): provider},
	}
	fmt.Fprintln(p.out, "Optional capability advert endpoint for the experimental FIPS mesh: a public address")
	fmt.Fprintln(p.out, "peers can reach, e.g. udp:203.0.113.7:7444, tcp:agent.example.org:7444, tor:<onion>:7444,")
	fmt.Fprintln(p.out, "or \"nat\" to rely on relay signalling + STUN. Press Enter to skip.")
	endpoint, err := p.ask("Endpoint", "")
	if err != nil || strings.TrimSpace(endpoint) == "" {
		return req, err
	}
	if req["capability_advert"], err = buildCapabilityAdvert(p, endpoint, write); err != nil {
		return nil, err
	}
	return req, nil
}

func buildCapabilityAdvert(p *prompter, endpoint string, writeRelays []string) (map[string]any, error) {
	advert := map[string]any{"identifier": nostruntime.FIPSOverlayAdvertIdentifier, "version": nostruntime.FIPSOverlayAdvertVersion}
	if strings.EqualFold(strings.TrimSpace(endpoint), "nat") {
		signal, err := p.list("Signal relays", strings.Join(writeRelays, ","))
		if err != nil {
			return nil, err
		}
		stun, err := p.list("STUN servers (host:port, comma-separated)", "")
		if err != nil {
			return nil, err
		}
		advert["endpoints"] = []map[string]string{{"transport": "udp", "addr": "nat"}}
		advert["signalRelays"], advert["stunServers"] = signal, stun
		return advert, nil
	}
	transport, addr, ok := strings.Cut(strings.TrimSpace(endpoint), ":")
	if !ok || addr == "" {
		return nil, fmt.Errorf("endpoint must look like transport:host:port")
	}
	advert["endpoints"] = []map[string]string{{"transport": strings.ToLower(transport), "addr": addr}}
	return advert, nil
}

func setupCall(ctx context.Context, c setupCaller, method string, params any, out any) error {
	raw, err := c.Call(ctx, method, params)
	if err != nil {
		if strings.HasPrefix(err.Error(), method+":") {
			return err
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: decode result: %w", method, err)
	}
	return nil
}

// askOnboardModel asks for the main agent's model; the daemon cannot answer
// chats without one. Anthropic gets the same default the daemon uses.
func askOnboardModel(p *prompter, providerID string) (string, error) {
	def := ""
	if strings.EqualFold(strings.TrimSpace(providerID), "anthropic") {
		def = "claude-sonnet-4-5"
	}
	for {
		model, err := p.ask("Model (e.g. claude-sonnet-4-5, gpt-4.1, openrouter/<vendor>/<model>)", def)
		if err != nil {
			return "", err
		}
		if model = strings.TrimSpace(model); model != "" {
			return model, nil
		}
		fmt.Fprintln(p.out, "A model is required so the agent can answer chats.")
	}
}

func offerDaemonService(p *prompter, o onboardOptions) error {
	if o.noService {
		fmt.Fprintf(p.out, "\nStart the agent with:\n  metiq daemon start --bootstrap %s\n", o.bootstrap)
		return nil
	}
	install := o.serviceYes
	if !install {
		var err error
		install, err = p.confirm("\nInstall metiqd as a background service, start it now and at login", true)
		if err != nil {
			return err
		}
	}
	if !install {
		fmt.Fprintf(p.out, "Start the agent later with:\n  metiq daemon start --bootstrap %s\n", o.bootstrap)
		return nil
	}
	// A service daemon left running from before onboarding holds the old
	// bootstrap (no identity, no gateway), and install refuses to change a
	// running registration, so stop it first. Stop is a no-op when the service
	// is not installed or not running.
	mode := "--service"
	if runtime.GOOS == "windows" {
		mode = "--user-task"
	}
	if err := runDaemon([]string{mode, "stop"}); err != nil {
		return fmt.Errorf("stop existing daemon service: %w", err)
	}
	args := []string{mode, "install", "--autostart", "--bootstrap", o.bootstrap, "--config", o.config}
	if o.metiqd != "" {
		args = append(args, "--bin", o.metiqd)
	}
	if err := runDaemon(args); err != nil {
		return fmt.Errorf("install daemon service: %w", err)
	}
	if err := runDaemon([]string{mode, "start"}); err != nil {
		return fmt.Errorf("start daemon service: %w", err)
	}
	fmt.Fprintf(p.out, "✓ metiqd service installed, started, and set to start at login. Check it with: metiq daemon %s status\n", mode)
	return nil
}

// ---- first-run daemon process -------------------------------------------

type firstRunDaemon struct {
	cmd          *exec.Cmd
	done         chan error
	setupToken   string
	wsURL        string
	gatewayToken string
	stopped      bool
}

func resolveMetiqdBinary(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	name := "metiqd"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if self, err := os.Executable(); err == nil {
		if sibling := filepath.Join(filepath.Dir(self), name); fileIsExecutable(sibling) {
			return sibling, nil
		}
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("metiqd not found next to metiq or on PATH; pass --metiqd")
	}
	return path, nil
}

func fileIsExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

func freeLoopbackAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// parseFirstRunLine extracts the setup token or gateway URL announced by
// metiqd's first-run mode. Log prefixes (timestamps) are ignored.
func parseFirstRunLine(line string) (token, wsURL string) {
	if i := strings.Index(line, firstRunTokenMarker); i >= 0 {
		token = strings.TrimSpace(line[i+len(firstRunTokenMarker):])
	}
	if i := strings.Index(line, firstRunGatewayMarker); i >= 0 {
		wsURL = strings.TrimSpace(line[i+len(firstRunGatewayMarker):])
	}
	return token, wsURL
}

func onboardLogPath(bootstrap string) string {
	return filepath.Join(filepath.Dir(bootstrap), "onboard-metiqd.log")
}

// startFirstRunDaemon launches metiqd and waits for its gateway announcement
// (and, for a fresh onboarding, the one-time setup token, which metiqd prints
// only when it creates the onboarding state).
func startFirstRunDaemon(ctx context.Context, bin, bootstrap, cfg string, needToken bool, notice io.Writer) (*firstRunDaemon, error) {
	addr, err := freeLoopbackAddr()
	if err != nil {
		return nil, fmt.Errorf("reserve loopback port: %w", err)
	}
	gatewayToken, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(bootstrap), 0o700); err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		// Reaping the signed generation directly also reaps the first-run
		// daemon when onboarding is cancelled.
		bin, err = installlayout.ResolveLauncher(bin)
		if err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(bin, "--bootstrap", bootstrap, "--config", cfg,
		"--gateway-ws-addr", addr, "--gateway-ws-token", gatewayToken)
	cmd.Stdout = io.Discard
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	// metiqd's log is the only record of relay and signer progress during
	// setup; keep it (minus the setup token) where the operator can read it.
	logFile, err := os.OpenFile(onboardLogPath(bootstrap), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open onboarding log: %w", err)
	}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	d := &firstRunDaemon{cmd: cmd, done: make(chan error, 1), gatewayToken: gatewayToken}
	type announce struct{ token, wsURL string }
	lines := make(chan announce, 4)
	var tail []string
	go func() {
		defer logFile.Close()
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if !strings.Contains(line, firstRunTokenMarker) {
				fmt.Fprintln(logFile, line)
			}
			// A remote signer's approval link is only ever logged by metiqd.
			if i := strings.Index(line, config.NIP46AuthURLMarker); i >= 0 {
				fmt.Fprintf(notice, "\nYour signer requires approval. Open this link:\n  %s\n", strings.TrimSpace(line[i+len(config.NIP46AuthURLMarker):]))
				continue
			}
			if tok, url := parseFirstRunLine(line); tok != "" || url != "" {
				lines <- announce{tok, url}
				continue
			}
			if len(tail) == 8 {
				tail = tail[1:]
			}
			tail = append(tail, line)
		}
		if err := sc.Err(); err != nil {
			tail = append(tail, "(stderr unreadable: "+err.Error()+")")
		}
		close(lines)
		_, _ = io.Copy(io.Discard, stderr) // never let the child block on a full pipe
		d.done <- cmd.Wait()
	}()
	deadline := time.NewTimer(firstRunStartupLimit)
	defer deadline.Stop()
	for (needToken && d.setupToken == "") || d.wsURL == "" {
		select {
		case a, ok := <-lines:
			if !ok {
				d.Stop()
				return d, fmt.Errorf("metiqd stopped before the onboarding gateway was ready:\n  %s", strings.Join(tail, "\n  "))
			}
			if a.token != "" {
				d.setupToken = a.token
			}
			if a.wsURL != "" {
				d.wsURL = a.wsURL
			}
		case <-deadline.C:
			d.Stop()
			return d, fmt.Errorf("metiqd did not announce its onboarding gateway within %s", firstRunStartupLimit)
		case <-ctx.Done():
			d.Stop()
			return d, ctx.Err()
		}
	}
	// Keep draining stderr so the child never blocks on a full pipe.
	go func() {
		for range lines {
		}
	}()
	return d, nil
}

// Stop terminates the foreground daemon. After activation metiqd continues
// into normal startup; the operator's long-running daemon is the OS service.
func (d *firstRunDaemon) Stop() {
	if d == nil || d.stopped || d.cmd.Process == nil {
		return
	}
	d.stopped = true
	_ = d.cmd.Process.Signal(os.Interrupt)
	select {
	case <-d.done:
	case <-time.After(15 * time.Second):
		_ = d.cmd.Process.Kill()
		<-d.done
	}
}

type setupGatewayClient struct{ c *metiqclient.Client }

func dialSetupGateway(ctx context.Context, wsURL, token string) (*setupGatewayClient, error) {
	c, err := metiqclient.Dial(ctx, metiqclient.Options{
		Endpoint:    wsURL,
		MinProtocol: protocol.MinProtocolVersion,
		MaxProtocol: protocol.CurrentProtocolVersion,
		Client:      metiqclient.ClientMetadata{ID: "cli", Version: version, Platform: runtime.GOOS, Mode: "cli"},
		Role:        "operator",
		Credentials: func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: token}, nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("connect onboarding gateway: %w", err)
	}
	return &setupGatewayClient{c: c}, nil
}

func (s *setupGatewayClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return s.c.Call(ctx, method, raw)
}

func (s *setupGatewayClient) Close() { _ = s.c.Close() }

// ---- prompts ----------------------------------------------------------------

// prompter reads answers on a background goroutine so Ctrl-C (ctx) can
// interrupt a blocked prompt and let the caller stop the child daemon.
type prompter struct {
	ctx      context.Context
	in       *bufio.Reader
	out      io.Writer
	secretFd int // -1 when stdin is not a terminal
}

type promptResult struct {
	text string
	err  error
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	p := &prompter{ctx: context.Background(), in: bufio.NewReader(in), out: out, secretFd: -1}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		p.secretFd = int(f.Fd())
	}
	return p
}

func (p *prompter) await(read func() (string, error)) (string, error) {
	ch := make(chan promptResult, 1)
	go func() {
		text, err := read()
		ch <- promptResult{text, err}
	}()
	select {
	case r := <-ch:
		return r.text, r.err
	case <-p.ctx.Done():
		fmt.Fprintln(p.out)
		return "", p.ctx.Err()
	}
}

func (p *prompter) line() (string, error) {
	return p.await(func() (string, error) {
		s, err := p.in.ReadString('\n')
		if err == io.EOF && s == "" {
			return "", fmt.Errorf("onboarding needs interactive input (stdin closed)")
		}
		if err != nil && err != io.EOF {
			return "", err
		}
		return strings.TrimSpace(s), nil
	})
}

func (p *prompter) ask(label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(p.out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(p.out, "%s: ", label)
	}
	v, err := p.line()
	if err != nil {
		return "", err
	}
	if v == "" {
		v = def
	}
	return v, nil
}

func (p *prompter) require(label string) (string, error) {
	for {
		v, err := p.ask(label, "")
		if err != nil || v != "" {
			return v, err
		}
		fmt.Fprintln(p.out, "  a value is required")
	}
}

func (p *prompter) list(label, def string) ([]string, error) {
	for {
		v, err := p.ask(label, def)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
		fmt.Fprintln(p.out, "  at least one value is required")
	}
}

func (p *prompter) secret(label string) (string, error) {
	if p.secretFd < 0 {
		return p.require(label)
	}
	saved, err := term.GetState(p.secretFd)
	if err != nil {
		return "", err
	}
	defer func() { _ = term.Restore(p.secretFd, saved) }() // echo back on after Ctrl-C
	for {
		fmt.Fprintf(p.out, "%s (hidden): ", label)
		v, err := p.await(func() (string, error) {
			raw, err := term.ReadPassword(p.secretFd)
			return strings.TrimSpace(string(raw)), err
		})
		fmt.Fprintln(p.out)
		if err != nil {
			return "", err
		}
		if v != "" {
			return v, nil
		}
		fmt.Fprintln(p.out, "  a value is required")
	}
}

func (p *prompter) confirm(label string, def bool) (bool, error) {
	hint := "Y/n"
	if !def {
		hint = "y/N"
	}
	for {
		v, err := p.ask(label+" ("+hint+")", "")
		if err != nil {
			return false, err
		}
		switch strings.ToLower(v) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
}
