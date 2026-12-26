package main

import (
	"context"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
)

func (h controlRPCHandler) handleMemoryLinkEvidence(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	req, err := methods.DecodeMemoryLinkEvidenceParams(in.Params)
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	p, err := authenticatedGatewayOperator(ctx)
	if err != nil {
		return out, err
	}
	if !protocol.OperatorScopeAllows(protocol.MethodScopeOperatorRead, p.Scopes) {
		return out, invalidMemoryRequest{fmt.Errorf("operator.read scope required")}
	}
	proposed := memoryValue(req.IncludeProposed, false)
	if proposed && !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return out, errMemoryEditorForbidden
	}
	agent, err := h.resolveMemoryAgent(strings.TrimSpace(memoryValue(req.AgentID, "")))
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	if _, ready := memory.MemoryAuthorityReadiness(h.deps.memoryIndex); !ready {
		return out, errMemoryEditorUnavailable
	}
	if !h.canReadPrivateMemory(p) {
		if req.Cursor != nil {
			return out, errMemoryCursorStale
		}
		out.Result = methods.MemoryLinkEvidenceResult{Items: []methods.MemoryLinkEvidenceItem{}}
		return out, nil
	}
	conn, ok := gatewayws.ConnectionIDFromContext(ctx)
	cache, _ := ctx.Value(memoryRecentCacheKey{}).(*memoryRecentCache)
	if !ok || cache == nil {
		return out, errMemoryEditorUnavailable
	}
	binding, err := json.Marshal(struct {
		Method, Connection, Agent, Link, Credential string
		IncludeProposed, Shared                     bool
		Principal                                   gatewayws.ControlPrincipal
	}{methods.MethodMemoryLinkEvidence, conn, agent, req.LinkID, p.DeviceCredentialID, proposed, p.SharedTokenAuthenticated, p})
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	codec, err := memoryCursorCipher()
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	var snapshot *memoryRecentSnapshot
	offset := 0
	if req.Cursor != nil {
		sealed, err := base64.RawURLEncoding.DecodeString(*req.Cursor)
		if err != nil {
			return out, errMemoryCursorStale
		}
		raw, err := codec.Open(nil, nil, sealed, binding)
		var cur memoryRecentCursor
		if err != nil || json.Unmarshal(raw, &cur) != nil || cur.Offset <= 0 {
			return out, errMemoryCursorStale
		}
		snapshot = cache.get(conn, cur.Snapshot)
		if snapshot == nil || snapshot.evidence.Revision == "" {
			return out, errMemoryCursorStale
		}
		offset = cur.Offset
	} else {
		cache.get(conn, "")
		snapshot = &memoryRecentSnapshot{id: memory.NewMemoryRecordID(), expires: cache.now().Add(memoryRecentTTL)}
	}
	access := h.gatewayMemoryAccess(ctx, p, agent)
	page, err := memory.ReadMemoryLinkEvidence(ctx, h.deps.memoryIndex, access, req.LinkID, proposed, offset, memoryValue(req.Limit, methods.MemoryGraphDefaultLimit))
	if err == nil && req.Cursor != nil && (page.View != snapshot.evidence || len(page.Items) == 0) {
		err = memory.ErrGraphReadChanged
	}
	if err != nil {
		if req.Cursor != nil && errors.Is(err, memory.ErrGraphReadChanged) {
			cache.remove(conn, snapshot)
		}
		return out, memoryGraphError(err, req.Cursor != nil)
	}
	result, err := pageMemoryLinkEvidence(page, offset, gatewayws.ResponsePayloadBudget(ctx), codec, binding, snapshot.id)
	if err != nil {
		return out, err
	}
	if len(result.Items) != 0 {
		// Reopen the store view before delivery, rechecking every dependency
		// against current records, current link revision and live session access.
		current, err := memory.ReadMemoryLinkEvidence(ctx, h.deps.memoryIndex, access, req.LinkID, proposed, 0, 0)
		if err == nil && (current.View != page.View || !cache.now().Before(snapshot.expires) || !h.canReadPrivateMemory(p)) {
			err = memory.ErrGraphReadChanged
		}
		if err != nil {
			if req.Cursor != nil && errors.Is(err, memory.ErrGraphReadChanged) {
				cache.remove(conn, snapshot)
			}
			return out, memoryGraphError(err, req.Cursor != nil)
		}
	}
	if req.Cursor == nil && result.NextCursor != "" {
		snapshot.evidence = page.View
		cache.put(ctx, conn, snapshot)
	}
	out.Result = result
	return out, nil
}

func pageMemoryLinkEvidence(page memory.GraphLinkEvidencePage, offset, budget int, codec cipher.AEAD, binding []byte, id string) (methods.MemoryLinkEvidenceResult, error) {
	result := methods.MemoryLinkEvidenceResult{Items: []methods.MemoryLinkEvidenceItem{}}
	size := len(`{"items":[]}`)
	if size >= budget {
		return result, errMemoryResourceLimit
	}
	for i, ev := range page.Items {
		item := methods.MemoryLinkEvidenceItem{VersionID: ev.RecordID, RecordID: ev.RecordID, Role: string(ev.Role)}
		wire, err := json.Marshal(item)
		if err != nil {
			return result, errMemoryEditorUnavailable
		}
		extra := len(wire)
		if i != 0 {
			extra++
		}
		cursor := ""
		wireSize := size + extra
		if page.More || i+1 < len(page.Items) {
			// The cursor points at the first omitted entry, even if it
			// was omitted due to byte budget rather than item count.
			raw, _ := json.Marshal(memoryRecentCursor{Snapshot: id, Offset: offset + i + 1})
			cursor = base64.RawURLEncoding.EncodeToString(codec.Seal(nil, nil, raw, binding))
			wireSize += len(`,"nextCursor":""`) + len(cursor)
		}
		if wireSize >= budget {
			if i == 0 {
				return result, errMemoryResourceLimit
			}
			break
		}
		result.Items = append(result.Items, item)
		result.NextCursor = cursor
		size += extra
	}
	return result, nil
}
