package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/term"

	"metiq/internal/gateway/methods"
)

// Each slash command either shares a CLI handler or explicitly fails closed.
var gatewayCommands = []gatewayCommand{
	{"sessions", "fork", "fork", methods.MethodSessionsFork, "sessionKey entryId", "", "fork a session at a transcript entry"},
	{"sessions", "compact", "compact", methods.MethodSessionsCompact, "session_id", "", "compact a session transcript"},
	{"sessions", "usage", "usage", methods.MethodSessionsUsage, "key", "", "show recorded session usage"},
	{"models", "catalog", "model", methods.MethodModelsList, "", "", "show the gateway model catalog"},
	{"models", "auth-status", "", methods.MethodModelsAuthStatus, "", "provider", "show model provider authentication status"},
	{"tools", "profile", "permissions", methods.MethodToolsProfileGet, "", "agent_id", "show an agent's tool permission profile (read-only)"},
	{"status", "gateway", "status", methods.MethodStatus, "", "", "show daemon status over gateway v4"},
	{slash: "resume", summary: "resume the selected chat or switch to another session"},
	{slash: "approve", summary: "decide a pending execution approval"},
	{slash: "answer", summary: "answer a pending question"},
	{slash: "steer", summary: "send input to the exact active run"},
	{slash: "steer-now", summary: "request immediate admission of a queued input"},
	{slash: "pending", summary: "list or recover your retired inputs"},
	{slash: "dismiss", summary: "dismiss your retired inputs"},
	{slash: "diff", summary: "no authorized workspace diff operation is available"},
	{"sessions", "review", "review", methods.MethodOpenclawChangesList, "sessionKey", "", "review workspace file state (not a diff)"},
	{"diagnostics", "capabilities", "", methods.MethodDiagnosticsCapabilities, "", "", "show daemon diagnostics capabilities"},
	{"mcp", "auth-status", "", methods.MethodMCPAuthStatus, "", "", "show MCP authentication status"},
	{"agent", "submit", "", methods.MethodAgent, "session_id message", "", "submit an agent turn and return its run ID"},
	{"audit", "list", "", methods.MethodAuditActivityList, "", "session_id", "list lifecycle activity"},
	{"devices", "list", "", methods.MethodDevicePairList, "", "", "list pending and paired gateway devices"},
	{"devices", "approve", "", methods.MethodDevicePairApprove, "request_id", "", "approve a pending device request"},
	{"devices", "reject", "", methods.MethodDevicePairReject, "request_id", "", "reject a pending device request"},
	{"pairing", "list", "", methods.MethodChannelsPairingList, "", "channel account_id", "list pending channel DM access requests"},
	{"pairing", "approve", "", methods.MethodChannelsPairingApprove, "channel account_id request_id", "", "approve a channel DM access request"},
	{"pairing", "dismiss", "", methods.MethodChannelsPairingDismiss, "channel account_id request_id", "", "dismiss a channel DM access request"},
	{"tools", "catalog", "", methods.MethodToolsCatalog, "", "agent_id", "show registered tools"},
	{"worktrees", "list", "", methods.MethodWorktreesList, "", "", "list daemon-managed worktrees"},
	{"memory", "status", "memory-status", methods.MethodMemoryStatus, "", "agentId", "show gateway memory provider status"},
	{"memory", "get", "", methods.MethodMemoryGet, "reference:json", "agentId from:json lines:json", "read an authorized memory reference"},
	{"memory", "forget", "", methods.MethodMemoryForget, "agentId sessionKey sessionId", "", "irreversibly forget a session; retry the same target if pending"},
	{"memory", "intent-arm", "", methods.MethodMemoryIntentArm, "agentId sessionKey sessionId id trigger reminder", "ttlSeconds:json cooldownSeconds:json maxFires:json", "arm a private Nostr DM reminder"},
	{"memory", "intent-cancel", "", methods.MethodMemoryIntentCancel, "agentId sessionKey sessionId id", "", "cancel a standing reminder"},
	{"cron", "history", "cron-history", methods.MethodCronHistory, "id runId", "cursor limit:json", "show an exact cron run transcript"},
	{"cron", "acknowledge-failure", "cron-acknowledge-failure", methods.MethodCronAcknowledgeFailure, "id failedAtMs:json", "", "acknowledge the specified cron failure"},
	{"sessions", "steer-target", "steer-target", methods.MethodSessionsSteerTarget, "sessionKey", "", "identify the active steering target"},
	{"sessions", "steer-active", "", methods.MethodSessionsSteerActive, "sessionKey sessionId runId idempotencyKey message", "", "send input to an exact active run"},
	{"sessions", "steer-now", "", methods.MethodChatSteerNow, "sessionKey sessionId runId", "retryQueued:json", "inspect or retry admission of a queued input ID"},
	{"sessions", "pending-inputs", "", methods.MethodChatPendingInputsOwn, "sessionKey", "inputId", "list or recover your retired inputs"},
	{"sessions", "dismiss-inputs", "", methods.MethodChatPendingInputsDismiss, "sessionKey sessionId inputIds:json", "", "dismiss your selected retired inputs"},
	{"sessions", "reactions", "reactions", methods.MethodSessionReactionsList, "sessionKey", "", "list session reactions"},
	{"sessions", "react", "react", methods.MethodSessionReactionsSet, "sessionKey messageId emoji", "remove:json", "set or remove your reaction"},
	{"sessions", "files-stat", "files-stat", methods.MethodSessionsFilesStat, "sessionKey files:json", "", "stat authorized session file references"},
	{"sessions", "files-assets", "", methods.MethodSessionsFilesAssets, "sessionKey path refs:json", "messageEntryId", "resolve authorized file assets"},
	{"skills", "library-list", "skills-library", methods.MethodSkillsLibraryList, "", "scope", "list skills library metadata"},
	{"skills", "library-read", "skill-read", methods.MethodSkillsLibraryRead, "skillId", "revision sessionKey", "read a library skill revision"},
	{"skills", "library-save", "", methods.MethodSkillsLibrarySave, "slug content expectedRevision:json", "skillId retainFiles:json", "create or update a library skill revision"},
	{"skills", "library-mutate", "", methods.MethodSkillsLibraryMutate, "skillId expectedRevision action", "revision", "change a library skill"},
	{"skills", "library-activate", "", methods.MethodSkillsLibraryActivate, "sessionKey action", "skillId revision", "change skill selections for the next turn"},
	{"skills", "library-import", "", methods.MethodSkillsLibraryImport, "slug source:json", "", "import a pinned library skill"},
	{"sessions", "move", "", methods.MethodSessionsMove, "key expected:json target:json", "abandonSource:json", "move a session with placement preconditions"},
	{"sessions", "start-terminal", "", methods.MethodSessionsCatalogStartTerminal, "catalogId agentId cwd", "hostId initialMessage", "start a catalog terminal"},
	{"sessions", "companion-ask", "", methods.MethodSessionsCompanionAsk, "sessionKey question", "", "ask the session companion"},
	{"sessions", "companion-state", "companion-state", methods.MethodSessionsCompanionState, "sessionKey", "", "show session companion state"},
	{"sessions", "companion-reset", "companion-reset", methods.MethodSessionsCompanionReset, "sessionKey", "", "reset session companion state"},
	{"plugins", "inspect", "plugin-inspect", methods.MethodPluginsInspect, "pluginId", "", "inspect an installed plugin"},
}

type gatewayCommand struct {
	group, sub, slash, method string
	required, optional        string // positional arguments in wire-key order
	summary                   string
}

func (c gatewayCommand) needsConfirmation() bool {
	switch c.method {
	case methods.MethodMemoryForget, methods.MethodCronAcknowledgeFailure, methods.MethodChatPendingInputsDismiss,
		methods.MethodSessionsMove, methods.MethodSessionsCompanionReset,
		methods.MethodSessionsCatalogStartTerminal, methods.MethodSkillsLibrarySave,
		methods.MethodSkillsLibraryMutate, methods.MethodSkillsLibraryActivate, methods.MethodSkillsLibraryImport:
		return true
	}
	return false
}

func (c gatewayCommand) usage() string {
	line := c.group + " " + c.sub
	for _, key := range strings.Fields(c.required) {
		line += " <" + key + ">"
	}
	for _, key := range strings.Fields(c.optional) {
		line += " [" + key + "]"
	}
	return line
}

type slashCallerKey struct{}
type slashCaller struct {
	sessionKey string
	call       func(context.Context, string, any) (json.RawMessage, error)
	resume     func([]string) error
	operator   func() error
}

func (c gatewayCommand) run(ctx context.Context, args []string, out io.Writer) error {
	active, inChat := ctx.Value(slashCallerKey{}).(slashCaller)
	if c.slash == "resume" {
		if !inChat {
			return fmt.Errorf("/resume requires metiq chat (or use metiq chat --resume SESSION)")
		}
		return active.resume(args)
	}
	switch c.slash {
	case "approve", "answer", "steer", "steer-now", "pending", "dismiss":
		if !inChat {
			return fmt.Errorf("/%s requires metiq chat", c.slash)
		}
		return active.operator()
	}
	if c.method == "" {
		return fmt.Errorf("/%s unsupported: %s", c.slash, c.summary)
	}
	fs := flag.NewFlagSet(c.usage(), flag.ContinueOnError)
	fs.SetOutput(out)
	url := fs.String("ws-url", "", "gateway WebSocket URL")
	token := fs.String("ws-token", "", "gateway bearer token")
	bootstrap := fs.String("bootstrap", "", "bootstrap config path")
	confirmed := false
	if c.needsConfirmation() {
		fs.BoolVar(&confirmed, "confirm", false, "confirm this operation without an interactive prompt")
	}
	fs.Usage = func() {
		fmt.Fprintf(out, "Usage: metiq %s\n%s\nGateway flags precede positional arguments:\n", c.usage(), c.summary)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if inChat && c.slash == "review" && fs.NArg() == 0 && active.sessionKey != "" {
		args = []string{active.sessionKey}
	} else {
		args = fs.Args()
	}
	required := strings.Fields(c.required)
	keys := append(required, strings.Fields(c.optional)...)
	if len(args) < len(required) || len(args) > len(keys) {
		return fmt.Errorf("usage: metiq %s", c.usage())
	}
	params := make(map[string]any, len(args))
	for i, value := range args {
		key, encoding, _ := strings.Cut(keys[i], ":")
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", key)
		}
		if encoding == "json" {
			if !json.Valid([]byte(value)) {
				return fmt.Errorf("%s must be valid JSON", key)
			}
			params[key] = json.RawMessage(value)
		} else {
			params[key] = value
		}
	}
	if c.needsConfirmation() && !confirmed {
		if inChat || !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("confirmation required: pass --confirm before the arguments")
		}
		fmt.Fprintf(out, "Confirm %s? Type yes to continue: ", c.method)
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(answer) != "yes" {
			return fmt.Errorf("operation not confirmed")
		}
	}
	// The deadline only bounds failures; a matching v4 response completes the request.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result json.RawMessage
	var err error
	if inChat {
		if *url != "" || *token != "" || *bootstrap != "" {
			return fmt.Errorf("gateway flags are not accepted inside chat")
		}
		result, err = active.call(ctx, c.method, params)
	} else {
		endpoint, credential, resolveErr := resolveGatewayWSURL(*url, *token, *bootstrap)
		if resolveErr != nil {
			return resolveErr
		}
		scope := methods.MethodDescriptor(c.method).Scope
		if c.method == methods.MethodSessionsMove {
			raw, marshalErr := json.Marshal(params)
			if marshalErr != nil {
				return marshalErr
			}
			if _, decodeErr := methods.DecodeSessionsMoveParams(raw); decodeErr != nil {
				return decodeErr
			}
			scope = methods.SessionsMoveScope(raw)
		}
		result, err = gatewayWSCall(ctx, endpoint, credential, c.method, params, scope)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", c.method, err)
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// dispatchSlash accepts tokenized input. A recognized unsupported command must
// not fall through as chat text. Chat supplies its active gateway and resume callback.
func dispatchSlash(ctx context.Context, args []string, out io.Writer) (bool, error) {
	if len(args) != 0 {
		for _, c := range gatewayCommands {
			if c.slash != "" && args[0] == "/"+c.slash {
				return true, c.run(ctx, args[1:], out)
			}
		}
	}
	return false, nil
}

func withGatewayCommands(cmd cliCommand, fallback func([]string) error) (cliCommand, func([]string) error) {
	var entries []gatewayCommand
	for _, c := range gatewayCommands {
		if c.group == cmd.Name {
			entries = append(entries, c)
			cmd.Details = append(cmd.Details, c.usage()+"  "+c.summary)
		}
	}
	if len(entries) == 0 {
		return cmd, fallback
	}
	return cmd, func(args []string) error {
		if len(args) != 0 {
			for _, c := range entries {
				if c.sub == args[0] {
					ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
					defer stop()
					return c.run(ctx, args[1:], os.Stdout)
				}
			}
		}
		if fallback != nil {
			return fallback(args)
		}
		return fmt.Errorf("usage: metiq help %s", cmd.Name)
	}
}
