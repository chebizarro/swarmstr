package main

import (
	"context"
	"log"
	"time"

	"metiq/internal/acp"
	"metiq/internal/acp/editorbackend"
	"metiq/internal/gateway/methods"
	"metiq/internal/store/state"
)

func configureEditorACPBackends(ctx context.Context, cfg state.ConfigDoc, approvals *execApprovalsRegistry) (*acp.BackendRegistry, func()) {
	registry := acp.NewBackendRegistry()
	configured, _ := cfg.Extra["editor_acp_backends"].(map[string]any)
	sc, _ := sandboxConfigFromDaemonAndRequest(cfg, methods.SandboxRunRequest{})
	var started []*editorbackend.Backend
	for _, vendor := range []string{"codex", "claude"} {
		raw, ok := configured[vendor].(map[string]any)
		if !ok {
			continue
		}
		adapter, err := editorbackend.Register(ctx, registry, editorbackend.Config{
			Vendor: vendor, Version: getCfgString(raw, "version"), Executable: getCfgString(raw, "executable"), SHA256: getCfgString(raw, "sha256"),
		}, sc, editorACPReviewer(approvals))
		if err != nil {
			log.Printf("editor ACP backend %s unavailable: %v", vendor, err)
			continue
		}
		started = append(started, adapter)
	}
	return registry, func() {
		for _, b := range started {
			b.Shutdown()
		}
	}
}

func editorACPReviewer(approvals *execApprovalsRegistry) editorbackend.Reviewer {
	return func(ctx context.Context, requested acp.ApprovalRequest) bool {
		if approvals == nil || ctx.Err() != nil {
			return false
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			return false
		}
		remaining := time.Until(deadline).Milliseconds()
		if remaining <= 0 {
			return false
		}
		rec, err := approvals.RequestOwned("system", map[string]any{
			"operation":   "editor-acp-tool",
			"description": truncateRunes(requested.Description, 512),
			"backend":     requested.Metadata["backend"],
			"sessionKey":  requested.Metadata["session_key"],
			"toolCallId":  requested.ID,
		}, int(remaining))
		if err != nil {
			return false
		}
		result, resolved, err := approvals.WaitForDecision(ctx, rec.ID, int(remaining))
		if !resolved {
			_, _, _ = approvals.terminalizePending(rec.ID, "editor ACP permission expired or disconnected")
		}
		return err == nil && ctx.Err() == nil && resolved && result.Decision == "approve" && result.Reason == "user"
	}
}
