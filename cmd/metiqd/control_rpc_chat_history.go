package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/autoreply"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type projectedChatRun struct {
	RunID           string `json:"runId"`
	SessionID       string `json:"sessionId"`
	AgentID         string `json:"agentId"`
	targetSessionID string
	control         *agent.RunSteeringControl
	incarnation     string
	hasPending      bool
	turnCtx         context.Context
}

// Track outer runs that own a chat projection, not DM sends or pending jobs.
func (r *chatAbortRegistry) trackProjectedChatRun(session, id, agent string) func() {
	return r.trackChatRun(&projectedChatRun{RunID: id, SessionID: session, AgentID: agent})
}

func (r *chatAbortRegistry) trackChatRun(run *projectedChatRun) func() {
	session, id := run.SessionID, run.RunID
	if r == nil || id == "" || session == "" {
		return func() {}
	}
	r.mu.Lock()
	if r.projected == nil {
		r.projected = make(map[string]map[string]*projectedChatRun)
	}
	if r.projected[session] == nil {
		r.projected[session] = make(map[string]*projectedChatRun)
	}
	previous := r.projected[session][id]
	r.projected[session][id] = run
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.projected[session][id] != run {
			return
		}
		// Binding steering temporarily enriches the outer managed run.
		// Restore its projection until terminal publication has finished.
		if previous != nil {
			r.projected[session][id] = previous
			return
		}
		delete(r.projected[session], id)
		if len(r.projected[session]) == 0 {
			delete(r.projected, session)
		}
	}
}

func (r *chatAbortRegistry) projectedChatRun(session string) *projectedChatRun {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.projected[session]) != 1 {
		return nil
	}
	for _, run := range r.projected[session] {
		return run
	}
	return nil
}

func historyPrincipal(ctx context.Context, in nostruntime.ControlRPCInbound) string {
	if principal, ok := gatewayws.PrincipalFromContext(ctx); ok {
		if !principal.Authenticated {
			return ""
		}
		return principal.Subject
	}
	return strings.TrimSpace(in.FromPubKey)
}

func (h controlRPCHandler) chatHistory(ctx context.Context, in nostruntime.ControlRPCInbound, req methods.ChatHistoryRequest) (map[string]any, error) {
	if h.deps.docsRepo == nil || h.deps.transcriptRepo == nil {
		return nil, fmt.Errorf("history repository unavailable")
	}
	doc, err := h.deps.docsRepo.GetSession(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	entries, err := h.deps.transcriptRepo.ListSessionAll(ctx, req.SessionID)
	if err != nil {
		return nil, err
	}
	var mailbox *autoreply.SteeringMailbox
	if h.deps.steeringMailboxes != nil {
		mailbox = h.deps.steeringMailboxes.GetIfExists(req.SessionID)
	}
	out, err := projectChatHistory(req, entries, mailbox.PendingFor(historyPrincipal(ctx, in)), h.deps.chatCancels.projectedChatRun(req.SessionID))
	if err != nil {
		return nil, err
	}
	out["cachePolicy"] = methods.ChatCachePolicyForSession(doc)
	return out, nil
}

func historyDigest(value any) string {
	// These values have been decoded from the store or built from wire primitives.
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// Bind the active prefix, not just its terminal message ID. Edits, compaction,
// branch changes and cross-session reuse fall back to a full snapshot.
func historyCursor(session string, entries []state.TranscriptEntryDoc) string {
	return "m1:" + strconv.Itoa(len(entries)) + ":" + historyDigest(struct {
		Session string
		Entries []state.TranscriptEntryDoc
	}{session, entries})
}

func historyBeforeCursor(session string, entries []state.TranscriptEntryDoc) string {
	return "p1" + strings.TrimPrefix(historyCursor(session, entries), "m1")
}

func projectChatHistory(req methods.ChatHistoryRequest, entries []state.TranscriptEntryDoc, pending []autoreply.PendingSteeringInput, run *projectedChatRun) (map[string]any, error) {
	if entries == nil {
		entries = []state.TranscriptEntryDoc{}
	}
	if req.BeforeCursor != "" {
		// Bind the page boundary including its first newer entry. Appends
		// don't invalidate it; edits or branch changes at/before it do.
		parts := strings.SplitN(req.BeforeCursor, ":", 3)
		if len(req.BeforeCursor) > 96 || len(parts) != 3 || parts[0] != "p1" {
			return nil, fmt.Errorf("chat.history: invalid beforeCursor")
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil || n <= 1 || n > len(entries) || req.BeforeCursor != historyBeforeCursor(req.SessionID, entries[:n]) {
			return nil, fmt.Errorf("chat.history: stale beforeCursor; fetch the latest history again")
		}
		entries = entries[:n-1]
	}
	start := max(0, len(entries)-req.Limit)
	delta := false
	if parts := strings.SplitN(req.Cursor, ":", 3); len(req.Cursor) <= 96 && len(parts) == 3 && parts[0] == "m1" {
		if n, err := strconv.Atoi(parts[1]); err == nil && n >= 0 && n <= len(entries) && len(entries)-n <= req.Limit && req.Cursor == historyCursor(req.SessionID, entries[:n]) {
			delta, start = true, n
		}
	}
	// Activity carries persisted tool identities, not their command or result text.
	activity := make([]map[string]any, 0)
	messages := make([]methods.ChatHistoryMessage, 0, len(entries)-start)
	for _, entry := range entries[start:] {
		message := methods.ChatHistoryMessage{TranscriptEntryDoc: entry}
		if entry.Role == "user" {
			message.ClientMessageID, _ = entry.Meta["client_message_id"].(string)
		}
		messages = append(messages, message)
		if id, _ := entry.Meta["tool_call_id"].(string); entry.Role == "tool" && id != "" {
			activity = append(activity, map[string]any{"messageId": entry.EntryID, "items": []map[string]any{{"itemId": id, "phase": "end", "kind": "tool", "title": "Tool result", "toolCallId": id}}})
		}
	}
	pendingPage := map[string]any{"items": pending}
	rev := methods.ChatHistoryState{PendingInputs: historyDigest(pendingPage), InFlightRun: historyDigest(run)}
	out := map[string]any{"kind": "full", "session_id": req.SessionID, "sessionKey": req.SessionID, "messages": messages, "deltaCursor": historyCursor(req.SessionID, entries), "stateRevision": rev, "activity": activity}
	if delta {
		out["kind"] = "delta"
	} else {
		if req.BeforeCursor == "" {
			out["entries"] = entries[:min(len(entries), req.Limit)]
		}
		if start > 0 {
			out["olderCursor"] = historyBeforeCursor(req.SessionID, entries[:start+1])
		}
	}
	if !delta || req.KnownState.PendingInputs != rev.PendingInputs {
		out["pendingInputs"] = pendingPage
	}
	if !delta || req.KnownState.InFlightRun != rev.InFlightRun {
		out["inFlightRun"] = run
	}
	return methods.ApplyCompatResponseAliases(out), nil
}
