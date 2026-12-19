package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/term"

	"metiq/internal/gateway/methods"
	"metiq/pkg/metiqclient"
)

func runChat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	url := fs.String("ws-url", "", "gateway WebSocket URL")
	token := fs.String("ws-token", "", "gateway bearer token")
	bootstrap := fs.String("bootstrap", "", "bootstrap config path")
	session := fs.String("session", "", "existing session key (default: create a session)")
	attach := fs.String("attach", "", "follow an existing session, including its active run")
	resume := fs.String("resume", "", "show existing history and follow the session")
	plain := fs.Bool("non-tty", false, "use line input and write only assistant replies to stdout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	key := ""
	for _, selected := range []string{*session, *attach, *resume} {
		if selected != "" {
			if key != "" || strings.TrimSpace(selected) == "" {
				return fmt.Errorf("choose one of --session, --attach or --resume")
			}
			key = strings.TrimSpace(selected)
		}
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("chat takes prompts on stdin")
	}
	endpoint, credential, err := resolveGatewayWSURL(*url, *token, *bootstrap)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	return (&terminalChat{
		options: metiqclient.Options{
			Endpoint: endpoint, Role: "operator", MinProtocol: 4, MaxProtocol: 4,
			Client: metiqclient.ClientMetadata{ID: "cli", Version: version, Platform: runtime.GOOS, Mode: "cli"},
			Credentials: func(context.Context) (metiqclient.Credentials, error) {
				return metiqclient.Credentials{Token: credential}, nil
			},
		},
		key: key, replay: *resume != "", tty: !*plain && term.IsTerminal(int(os.Stdin.Fd())),
		out: os.Stdout, ui: os.Stderr, backoff: time.Second,
	}).run(ctx, os.Stdin, signals)
}

type terminalChat struct {
	options     metiqclient.Options
	key         string
	replay, tty bool
	out, ui     io.Writer
	backoff     time.Duration

	client     *metiqclient.Client
	features   metiqclient.FeatureSet
	history    *metiqclient.ChatHistory
	lastEntry  string
	active     string
	preview    metiqclient.ChatPreview
	completed  map[string]string // run ID -> terminal text, or empty for non-success
	seen       map[string]bool   // durable entry IDs, independent of the live run stream
	approvals  map[string]chatApproval
	questions  map[string]chatQuestion
	secretMode chatSecretMode
	readSecret func(context.Context) (string, error)
}

func (t *terminalChat) allowed(method string) bool {
	if t.features.Role != "operator" || !slices.Contains(t.features.Methods, method) {
		return false
	}
	scope := methods.MethodDescriptor(method).Scope
	return slices.Contains(t.features.Scopes, scope) ||
		scope == "operator.read" && slices.Contains(t.features.Scopes, "operator.write") ||
		scope == "operator.sessions.read" && (slices.Contains(t.features.Scopes, "operator.read") || slices.Contains(t.features.Scopes, "operator.write"))
}

func (t *terminalChat) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if !t.allowed(method) {
		return nil, fmt.Errorf("%s unavailable (method or scope not granted)", method)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return t.client.Call(ctx, method, raw)
}

type chatLine struct {
	text string
	err  error
	eof  bool
}

func (t *terminalChat) run(ctx context.Context, in io.Reader, signals <-chan os.Signal) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mode := t.secretMode
	if mode == nil && t.tty {
		if f, ok := in.(*os.File); ok {
			mode = terminalSecretMode(f)
		}
	}
	input := newChatInput(ctx, in, mode)
	var lines <-chan chatLine
	t.readSecret = func(ctx context.Context) (string, error) {
		return input.secret(ctx, signals, func() {
			fmt.Fprint(t.ui, "Answer JSON (hidden): ")
		}, func() { fmt.Fprintln(t.ui) })
	}
	defer func() { t.readSecret = nil }()
	t.seen, t.completed = make(map[string]bool), make(map[string]string)
	var queued *chatLine
	var eof, interrupted bool
	delay := t.backoff
	for {
		connectCtx, stop := context.WithTimeout(ctx, 15*time.Second)
		c, err := metiqclient.Dial(connectCtx, t.options)
		stop()
		if err == nil {
			t.client, t.features = c, c.Features()
			var ready bool
			ready, err = t.follow(ctx, input, &lines, &queued, signals, &eof, &interrupted)
			state := c.State()
			c.Close()
			if err == nil {
				return nil
			}
			if ready {
				delay = t.backoff
			}
			if state.Connected || t.key == "" && errors.Is(err, metiqclient.ErrIndeterminate) {
				return err
			}
			err = state.Err
			if t.preview.RunID != "" {
				t.notice("draft interrupted; reconciling history")
			}
			t.preview = metiqclient.ChatPreview{}
			t.approvals, t.questions = nil, nil
		}
		if !chatReconnectable(err) || ctx.Err() != nil {
			return err
		}
		t.notice("gateway disconnected; reconnecting")
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-signals:
			timer.Stop()
			return nil
		}
		delay = min(2*delay, 15*time.Second)
	}
}

func chatReconnectable(err error) bool {
	var gateway *metiqclient.GatewayError
	if errors.As(err, &gateway) || errors.Is(err, metiqclient.ErrProtocol) {
		return false
	}
	var netErr net.Error
	var certErr *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	// TLS certificate failures can wrap a net.OpError, so only retry timeout
	// or socket operations, never a TLS verification or HTTP upgrade failure.
	if errors.As(err, &certErr) || errors.As(err, &unknownCA) {
		return false
	}
	var op *net.OpError
	return errors.Is(err, metiqclient.ErrResync) || errors.Is(err, io.EOF) ||
		errors.As(err, &op) && (op.Op == "dial" || op.Op == "read" || op.Op == "write") ||
		errors.As(err, &netErr) && netErr.Timeout()
}

func (t *terminalChat) follow(ctx context.Context, owner *chatInput, lines *<-chan chatLine, queued **chatLine, signals <-chan os.Signal, eof, interrupted *bool) (bool, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	names := []string{"chat"}
	for _, name := range []string{"tool.start", "tool.progress", "tool.result", "tool.error", "exec.approval.requested", "exec.approval.resolved", "question.requested", "question.resolved"} {
		if slices.Contains(t.features.Events, name) {
			names = append(names, name)
		}
	}
	if !t.allowed("events.subscribe") || !t.allowed("chat.history") {
		return false, fmt.Errorf("gateway did not grant v4 chat subscription and history access")
	}
	sub, err := t.client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: names})
	if err != nil {
		return false, err
	}
	if t.key == "" {
		key := "chat-" + rand.Text()
		if _, err := t.call(ctx, "sessions.create", map[string]string{"key": key}); err != nil {
			return false, err
		}
		t.key = key
		t.notice("session %s", key)
	}
	if err := t.syncHistory(ctx); err != nil {
		return false, err
	}
	if err := t.syncPrompts(ctx); err != nil {
		return false, err
	}
	if t.tty {
		t.notice("chat %s — enter a message, /resume [SESSION], or Ctrl-C", t.key)
	}
	var abort <-chan error
	var runFailed error
	for {
		// Drain pushes already buffered during a snapshot before reading input
		// or deciding that EOF has no outstanding run to wait for.
		if !t.client.State().Connected {
			return true, t.client.State().Err
		}
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				return true, sub.State().Err
			}
			if err := t.handleEvents(ctx, ev, sub.Events, &runFailed); err != nil {
				return true, err
			}
			continue
		default:
		}
		if *eof && t.active != "" && (len(t.approvals) != 0 || len(t.questions) != 0) {
			return true, fmt.Errorf("run requires operator input, but stdin is closed")
		}
		if *eof && t.active == "" {
			return true, runFailed
		}
		if *queued != nil && t.active == "" {
			line := **queued
			*queued = nil
			if err := t.input(ctx, line.text); err != nil {
				if errors.Is(err, errChatSecretInterrupted) {
					return true, nil
				}
				t.notice("%s", err)
				return true, err
			}
			if t.active != "" {
				*interrupted = false
			}
			continue
		}
		if *lines == nil && !*eof && *queued == nil {
			*lines = owner.line(ctx)
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-signals:
			if *interrupted || t.active == "" {
				return true, nil
			}
			*interrupted = true
			ch := make(chan error, 1)
			abort = ch
			key := t.key
			worker := terminalChat{client: t.client, features: t.features}
			go func() {
				var ack struct{ Aborted bool }
				raw, err := worker.call(ctx, "chat.abort", map[string]string{"session_id": key})
				if err == nil && (json.Unmarshal(raw, &ack) != nil || !ack.Aborted) {
					err = fmt.Errorf("gateway did not cancel a run")
				}
				ch <- err
			}()
			t.notice("cancel requested; Ctrl-C again to exit")
		case err := <-abort:
			abort = nil
			if err != nil {
				t.notice("%s", err)
			}
		case ev, ok := <-sub.Events:
			if !ok {
				return true, sub.State().Err
			}
			if err := t.handleEvents(ctx, ev, sub.Events, &runFailed); err != nil {
				return true, err
			}
		case line := <-*lines:
			*lines = nil
			if line.eof {
				if line.err != nil {
					return true, line.err
				}
				*eof = true
				*lines = nil
				continue
			}
			if !t.tty && t.active != "" && !strings.HasPrefix(strings.TrimSpace(line.text), "/") {
				*queued = &line
				continue
			}
			wasIdle := t.active == ""
			if err := t.input(ctx, line.text); err != nil {
				if errors.Is(err, errChatSecretInterrupted) {
					return true, nil
				}
				t.notice("%s", err)
				if !t.client.State().Connected || !t.tty && !strings.HasPrefix(strings.TrimSpace(line.text), "/") {
					if !t.client.State().Connected {
						return true, t.client.State().Err
					}
					return true, err
				}
			} else if wasIdle && t.active != "" {
				*interrupted = false
			}
		}
	}
}

func (t *terminalChat) input(ctx context.Context, line string) error {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	if strings.HasPrefix(line, "/") {
		ctx = context.WithValue(ctx, slashCallerKey{}, slashCaller{
			sessionKey: t.key,
			call:       t.call,
			operator:   func() error { return t.operatorInput(ctx, line) },
			resume: func(args []string) error {
				if len(args) > 1 || t.active != "" && len(args) == 1 && args[0] != t.key {
					return fmt.Errorf("usage: /resume [SESSION]; cannot switch while a run is active")
				}
				if len(args) == 1 && args[0] != t.key {
					next := *t
					next.key, next.history, next.lastEntry, next.replay = args[0], nil, "", true
					next.approvals, next.questions = nil, nil
					next.seen, next.completed = make(map[string]bool), make(map[string]string)
					if err := next.syncHistory(ctx); err != nil {
						return err
					}
					t.key, t.history, t.lastEntry, t.active, t.replay = next.key, next.history, next.lastEntry, next.active, next.replay
					t.seen, t.completed, t.preview = next.seen, next.completed, metiqclient.ChatPreview{}
					t.approvals, t.questions = nil, nil
				} else if err := t.syncHistory(ctx); err != nil {
					return err
				}
				t.notice("session %s", t.key)
				return t.syncPrompts(ctx)
			},
		})
		if handled, err := dispatchSlash(ctx, strings.Fields(line), t.ui); handled {
			return err
		}
		return fmt.Errorf("unknown slash command %q", strings.Fields(line)[0])
	}
	if t.active != "" {
		return fmt.Errorf("run %s is active; use /steer TEXT to address it", t.active)
	}
	raw, err := t.call(ctx, "agent", map[string]string{"session_id": t.key, "message": line})
	if err != nil {
		return err
	}
	var response struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(raw, &response) != nil || response.RunID == "" {
		return fmt.Errorf("agent response did not identify the accepted run")
	}
	t.active = response.RunID
	return nil
}

// Do not allow network-controlled terminal escapes (including carriage return
// and OSC) in previews, tool output, prompts or final text.
func chatSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return '�'
		}
		return r
	}, s)
}

func (t *terminalChat) notice(format string, args ...any) {
	fmt.Fprintln(t.ui, chatSafe(fmt.Sprintf(format, args...)))
}
