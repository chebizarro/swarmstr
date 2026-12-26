package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

type memoryEditorError struct{ code, message string }

func (e *memoryEditorError) Error() string { return e.message }

var (
	errMemoryEditorForbidden   = &memoryEditorError{"MEMORY_FORBIDDEN", "memory mutation is not permitted"}
	errMemoryEditorNotFound    = &memoryEditorError{"MEMORY_NOT_FOUND", "memory record not found"}
	errMemoryCursorStale       = &memoryEditorError{"MEMORY_CURSOR_STALE", "memory cursor is stale"}
	errMemoryResourceLimit     = &memoryEditorError{"MEMORY_RESOURCE_LIMIT", "memory response exceeds resource limit"}
	errMemoryEditorUnavailable = &memoryEditorError{"", "memory authority unavailable"}
)

// Lineage cursors are stateless: no per-client snapshot or full list is kept.
// The process key and authenticated connection ID fence cursors across restarts
// and reconnects; the associated data also binds the caller and selectors.
var memoryCursorCipher = sync.OnceValues(func() (cipher.AEAD, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
})

type invalidMemoryRequest struct{ error }

func (e invalidMemoryRequest) Unwrap() error { return e.error }

type memoryListCursor struct {
	Lineages []string
	Expires  int64
}

func normalizedMemorySelectors(in []string) []string {
	out := make([]string, len(in))
	for i, value := range in {
		out[i] = strings.ToLower(strings.TrimSpace(value))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func memoryValue[T any](v *T, fallback T) T {
	if v != nil {
		return *v
	}
	return fallback
}

func memorySummary(r memory.MemoryRecord) methods.MemoryRecordSummary {
	clip := func(s string, maxRunes int) string {
		n := 0
		for i := range s {
			if n == maxRunes {
				return s[:i]
			}
			n++
		}
		return s
	}
	tags := make([]string, min(64, len(r.Tags)))
	for i := range tags {
		tags[i] = clip(r.Tags[i], 128)
	}
	return methods.MemoryRecordSummary{ID: r.ID, LineageID: r.LineageID, Type: r.Type, Scope: r.Scope,
		Subject: clip(r.Subject, 256), Summary: clip(r.Summary, 512), Tags: tags, UpdatedAt: r.UpdatedAt, Reference: memoryRecordReference(r)}
}

func memoryDetail(r memory.MemoryRecord) methods.MemoryRecordDetail {
	return methods.MemoryRecordDetail{
		MemoryRecordSummary: memorySummary(r), Confidence: r.Confidence, Pinned: r.Pinned,
		Durable: memory.MemoryRecordDurableFlag(r), ValidFrom: optionalMemoryTime(r.ValidFrom), ValidUntil: r.ValidUntil,
		Origin: string(r.OriginClass), SourceKind: r.Source.Kind, Tainted: r.Taint.ExternalTool || r.Taint.Network,
	}
}

func optionalMemoryTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (h controlRPCHandler) handleMemoryList(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	req, err := methods.DecodeMemoryListParams(in.Params)
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return out, err
	}
	if !protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, p.Scopes) {
		return out, invalidMemoryRequest{fmt.Errorf("invalid memory.list request: operator.read scope required")}
	}
	agentID, err := h.resolveMemoryAgent(strings.TrimSpace(memoryValue(req.AgentID, "")))
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	store := h.deps.memoryIndex
	authority := memory.MemoryEditorAuthority(store)
	if authority == nil {
		return out, errMemoryEditorUnavailable
	}
	page := methods.MemoryListResult{Records: make([]methods.MemoryRecordSummary, 0)}
	if !h.canReadPrivateMemory(p) {
		if req.Cursor != nil {
			return out, errMemoryCursorStale
		}
		out.Result = page
		return out, nil
	}
	connID, ok := gatewayws.ConnectionIDFromContext(ctx)
	if !ok {
		return out, invalidMemoryRequest{fmt.Errorf("invalid memory.list request: gateway connection required")}
	}
	limit := memoryValue(req.Limit, 50)
	scopes, types, tags := normalizedMemorySelectors(req.Scopes), normalizedMemorySelectors(req.Types), normalizedMemorySelectors(req.Tags)
	binding, err := json.Marshal(struct {
		Connection, Agent, Order, Credential string
		SharedToken                          bool
		Caller                               gatewayws.ControlPrincipal
		Scopes, Types, Tags                  []string
	}{connID, agentID, memoryValue(req.Order, "lineage"), p.DeviceCredentialID, p.SharedTokenAuthenticated, p, scopes, types, tags})
	if err != nil {
		return out, err
	}
	codec, err := memoryCursorCipher()
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	access := h.gatewayMemoryAccess(ctx, p, agentID)
	filter := memory.GraphRecordFilter{Scopes: scopes, Types: types, Tags: tags, Limit: 128}
	if memoryValue(req.Order, "lineage") == "recent" {
		return h.listRecentMemory(ctx, connID, codec, binding, req.Cursor, limit, filter, access)
	}
	admittedHead := func(lineage string) (memory.MemoryRecord, bool, error) {
		return memory.ReadAdmittedHead(ctx, store, access, lineage)
	}
	var after string
	if req.Cursor != nil {
		var cursor memoryListCursor
		sealed, err := base64.RawURLEncoding.DecodeString(*req.Cursor)
		if err != nil {
			return out, errMemoryCursorStale
		}
		raw, err := codec.Open(nil, nil, sealed, binding)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || len(cursor.Lineages) == 0 || time.Now().Unix() >= cursor.Expires {
			return out, errMemoryCursorStale
		}
		// Revalidate the preceding page's visibility, not its versions or
		// filter membership. An edit must not invalidate the lineage order.
		for _, lineage := range cursor.Lineages {
			if _, found, err := admittedHead(lineage); err != nil {
				return out, err
			} else if !found {
				return out, errMemoryCursorStale
			}
		}
		after = cursor.Lineages[len(cursor.Lineages)-1]
	}
	bytesLeft := gatewayws.ResponsePayloadBudget(ctx) - 256 // List metadata and fixed cursor overhead.
	more := false
	lineages := make([]string, 0, limit)
scan:
	for {
		filter.AfterLineageID = after
		batch, err := memory.ListAdmittedRecords(ctx, store, filter, access)
		if err != nil {
			return out, errMemoryEditorUnavailable
		}
		for _, r := range batch.Records {
			after = r.LineageID
			// Refresh the head after external admission. A concurrent edit must
			// neither disclose the old body nor move the lineage in the order.
			r, found, err := admittedHead(after)
			if err != nil {
				return out, errMemoryEditorUnavailable
			}
			if !found || (len(scopes) > 0 && !slices.Contains(scopes, r.Scope)) || (len(types) > 0 && !slices.Contains(types, r.Type)) {
				continue
			}
			if slices.ContainsFunc(tags, func(tag string) bool { return !slices.Contains(r.Tags, tag) }) {
				continue
			}
			summary := memorySummary(r)
			encoded, err := json.Marshal(summary)
			if err != nil {
				return out, err
			}
			lineageJSON, _ := json.Marshal(summary.LineageID)
			cost := len(encoded) + 1 + 2*(len(lineageJSON)+1) // Allow for base64 of the sealed cursor.
			if len(page.Records) == limit || cost > bytesLeft {
				if len(page.Records) == 0 {
					return out, errMemoryResourceLimit
				}
				more = true
				break scan
			}
			bytesLeft -= cost
			page.Records = append(page.Records, summary)
			lineages = append(lineages, r.LineageID)
		}
		if batch.NextCursor == "" {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	// Recheck selected versions and their session grants after scanning, so
	// a row admitted early in the page cannot survive a loss of visibility.
	for i, lineage := range lineages {
		head, found, err := admittedHead(lineage)
		if err != nil {
			return out, err
		}
		if !found || head.ID != page.Records[i].ID {
			return out, errMemoryCursorStale
		}
	}
	if more {
		cursor := memoryListCursor{Lineages: lineages, Expires: time.Now().Add(time.Minute).Unix()}
		raw, err := json.Marshal(cursor)
		if err != nil {
			return out, err
		}
		page.NextCursor = base64.RawURLEncoding.EncodeToString(codec.Seal(nil, nil, raw, binding))
	}
	out.Result = page
	return out, nil
}

func (h controlRPCHandler) handleMemoryPut(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	req, err := methods.DecodeMemoryPutParams(in.Params)
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil || !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return out, errMemoryEditorForbidden
	}
	identity := strings.TrimSpace(p.Subject)
	if identity == "" {
		identity = strings.TrimSpace(p.PubKey)
	}
	if identity == "" && p.SharedTokenAuthenticated {
		identity = "shared"
	}
	if identity == "" {
		return out, errMemoryEditorForbidden
	}
	actor := memory.GraphActor{ID: "operator:" + p.Method + ":" + identity, Admin: true, ManualOperator: true}
	agentID, err := h.resolveMemoryAgent(strings.TrimSpace(memoryValue(req.AgentID, "")))
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	actor.AgentID = agentID
	store := h.deps.memoryIndex
	authority := memory.MemoryEditorAuthority(store)
	if authority == nil {
		return out, errMemoryEditorUnavailable
	}
	writer := store.(memory.MemoryRecordStore) // SQLite authority or its hybrid index.
	if req.ID == nil {
		scope := memoryValue(req.Scope, memory.MemoryRecordScopeAgent)
		actor.PartitionKey, err = h.resolveOwnedMemoryMutationPartition(ctx, memory.ScopedContext{Scope: state.AgentMemoryScope(scope), AgentID: agentID})
		if err != nil {
			return out, errMemoryEditorForbidden
		}
		r := memory.MemoryRecord{ID: memory.NewMemoryRecordID(), Text: req.Text, Type: memoryValue(req.Type, memory.MemoryRecordTypeFact), Scope: scope,
			Subject: memoryValue(req.Subject, ""), Tags: req.Tags, Confidence: memoryValue(req.Confidence, .75), Pinned: memoryValue(req.Pinned, false),
			OriginClass: memory.MemoryOriginOwner, Metadata: map[string]any{"durable": memoryValue(req.Durable, false)}}
		memory.BindMemoryRecordAgent(&r, agentID)
		if err := writer.WriteMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), r); err != nil {
			return out, memoryEditorWriteError(err)
		}
		stored, found, err := writer.GetMemoryRecord(ctx, r.ID)
		if err != nil || !found {
			return out, errMemoryEditorUnavailable
		}
		out.Result = methods.MemoryPutResult{Record: memoryDetail(stored)}
		return out, nil
	}
	expected := strings.TrimSpace(*req.ID)
	access := h.gatewayMemoryAccess(ctx, p, agentID)
	old, found, err := memory.ReadAdmittedMemory(ctx, store, access.ForHistory(true), expected)
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	if !found || old.LineageID == "" {
		return out, errMemoryEditorNotFound
	}
	checkHead := func() error {
		head, found, err := memory.ReadAdmittedHead(ctx, store, access, old.LineageID)
		if err != nil {
			return errMemoryEditorUnavailable
		}
		if !found {
			return errMemoryEditorNotFound
		}
		if head.ID != expected {
			return &methods.PreconditionConflictError{Resource: "memory.record", ExpectedEvent: expected, CurrentEvent: head.ID}
		}
		return nil
	}
	if err := checkHead(); err != nil {
		return out, err
	}
	actor.PartitionKey, actor.SessionID = old.PartitionKey, old.Source.SessionID
	patch := map[string]any{"text": req.Text}
	if req.Type != nil {
		patch["type"] = *req.Type
	}
	if req.Scope != nil {
		patch["scope"] = *req.Scope
	}
	if req.Subject != nil {
		patch["subject"] = *req.Subject
	}
	if req.Tags != nil {
		patch["tags"] = req.Tags
	}
	if req.Confidence != nil {
		patch["confidence"] = *req.Confidence
	}
	if req.Pinned != nil {
		patch["pinned"] = *req.Pinned
	}
	if req.Durable != nil {
		patch["durable"] = *req.Durable
	}
	updated, err := writer.UpdateMemoryRecord(memory.WithMemoryWriteActor(ctx, actor), expected, patch)
	if errors.Is(err, memory.ErrGraphConflict) {
		if conflict := checkHead(); conflict != nil {
			return out, conflict
		}
		return out, &methods.PreconditionConflictError{Resource: "memory.record", ExpectedEvent: expected, CurrentEvent: expected}
	}
	if err != nil {
		return out, memoryEditorWriteError(err)
	}
	result := methods.MemoryPutResult{Record: memoryDetail(updated)}
	if updated.ID != expected {
		result.PreviousID = expected
	}
	out.Result = result
	return out, nil
}

func memoryEditorWriteError(err error) error {
	switch {
	case errors.Is(err, memory.ErrGraphInvalid):
		return invalidMemoryRequest{err}
	case errors.Is(err, memory.ErrGraphForbidden):
		return errMemoryEditorForbidden
	case errors.Is(err, memory.ErrGraphNotFound), errors.Is(err, memory.ErrSessionForgotten):
		return errMemoryEditorNotFound
	default:
		return errMemoryEditorUnavailable
	}
}
