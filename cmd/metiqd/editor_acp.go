package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"metiq/internal/agent"
	"metiq/internal/editoracp"
	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
	"metiq/internal/sandbox"
	"metiq/internal/store/state"
)

type editorTurnKey struct{}
type editorTurn struct {
	session editoracp.Session
	ask     editoracp.AskPermission
}

func editorACPHandler(ctx context.Context, token string, config *runtimeConfigStore, docs *state.DocsRepository, tools agent.ToolExecutor, index memory.Store) http.Handler {
	bootConfig := config.Get()
	mainConfig, _ := resolveAgentConfigByID(bootConfig, "main")
	defaultModel := strings.TrimSpace(mainConfig.Model)
	if defaultModel == "" {
		defaultModel = strings.TrimSpace(bootConfig.Agent.DefaultModel)
	}
	settings := editoracp.Settings{DefaultModel: defaultModel}
	// The existing prompt builder gives an operator-set agent level
	// precedence over the session setting. Don't offer a no-op selector.
	if strings.TrimSpace(mainConfig.ThinkingLevel) == "" {
		settings.ThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh"}
	}
	// Only models explicitly configured for the main agent may be selected.
	if defaultModel != "" {
		settings.Models = append(settings.Models, defaultModel)
		for _, m := range mainConfig.FallbackModels {
			m = strings.TrimSpace(m)
			if m != "" && m != defaultModel {
				settings.Models = append(settings.Models, m)
			}
		}
	}
	server := editoracp.NewServer(func(ctx context.Context, session editoracp.Session, prompt string, ask editoracp.AskPermission) (string, error) {
		ctrl := currentAgentRunController()
		cfg := config.Get()
		if _, disabled := soulFactoryAgentRuntimeDisabled(ctx, docs, "main"); disabled {
			return "", errors.New("main agent unavailable")
		}
		rt := ctrl.defaultRuntime
		if session.Model != defaultModel {
			live, _ := resolveAgentConfigByID(cfg, "main")
			found := false
			for _, v := range live.FallbackModels {
				if strings.TrimSpace(v) == session.Model {
					found = true
					break
				}
			}
			if !found {
				return "", errors.New("editor model is no longer configured")
			}
			var err error
			rt, err = buildRuntimeForAgentModel(cfg, live, session.Model, tools)
			if err != nil {
				return "", err
			}
		}
		if rt == nil {
			return "", errors.New("main agent unavailable")
		}
		allowed := resolvedAgentRuntimeToolAllowlist(ctx, cfg, docs, "main")
		// Do not expose host-side process, file, delegation or plugin tools to
		// this bridge. bash_exec is separately routed through an enforcing driver.
		editorAllowed := map[string]bool{}
		if allowed == nil || allowed["bash_exec"] {
			editorAllowed["bash_exec"] = true
		}
		filterable, ok := rt.(interface {
			Filtered(map[string]bool) agent.Runtime
		})
		if !ok {
			return "", errors.New("main runtime cannot confine editor tools")
		}
		rt = filterable.Filtered(editorAllowed)
		ctx = context.WithValue(ctx, editorTurnKey{}, editorTurn{session, ask})
		ctx = agent.ContextWithRunID(ctx, uuid.NewString())
		attempt := ctrl.runAgentTurnWithFallbacks(ctx, methods.AgentRequest{SessionID: session.ID, Message: prompt}, rt, nil, nil, index, nil)
		if attempt.Err != nil {
			return "", attempt.Err
		}
		if attempt.Result == nil {
			return "", errors.New("missing editor turn result")
		}
		return attempt.Result.Text, nil
	}, settings)
	return server.OperatorHandler(ctx, token)
}

// Only bash_exec reaches this path. The command has already passed the daemon
// permission and exact invocation checks; neither cwd nor env comes from Zed.
func runEditorShell(ctx context.Context, cfg state.ConfigDoc, approved sandbox.Config, command string) (string, error) {
	sc, driver := sandboxConfigFromDaemonAndRequest(cfg, methods.SandboxRunRequest{})
	if !sandbox.IsNativeDriver(driver) || !reflect.DeepEqual(sc, approved) {
		return "", errors.New("editor shell requires the configured seatbelt or bwrap sandbox")
	}
	runner, err := sandbox.NewBackendRunner(sc)
	if err != nil {
		return "", err
	}
	result, err := runner.Run(ctx, []string{"/bin/sh", "-c", command}, nil, "")
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(result)
	return string(raw), err
}

func decideEditorApproval(ctx context.Context, approvals *execApprovalsRegistry, ask editoracp.AskPermission, record execApprovalPendingRecord) error {
	review, cancel := context.WithDeadline(ctx, time.UnixMilli(record.ExpiresAt))
	defer cancel()
	allow := ask(review, editoracp.Permission{ID: record.ID, Title: record.Command})
	decision := "deny"
	if allow && review.Err() == nil {
		decision = "approve"
	}
	_, err := applyExecApprovalResolve(approvals, methods.ExecApprovalResolveRequest{ID: record.ID, Decision: decision, Reason: "editor ACP one-time decision"})
	if err != nil {
		return errors.New("editor approval was not recorded")
	}
	if decision != "approve" || review.Err() != nil {
		return errors.New("editor permission denied or cancelled")
	}
	return nil
}
