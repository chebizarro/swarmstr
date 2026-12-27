package main

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/observability/graphtrace"
	"metiq/internal/store/state"
)

func memoryGraphError(err error, cursor bool) error {
	var conflict *memory.GraphEditConflict
	switch {
	case err == nil:
		return nil
	case errors.As(err, &conflict):
		return &methods.PreconditionConflictError{Resource: conflict.Resource, ExpectedEvent: conflict.Expected, CurrentEvent: conflict.Current}
	case cursor && errors.Is(err, memory.ErrGraphReadChanged):
		return errMemoryCursorStale
	case errors.Is(err, memory.ErrGraphResourceLimit):
		return errMemoryResourceLimit
	default:
		return memoryEditorWriteError(err)
	}
}

type memoryGraphSnapshot struct {
	view      [sha256.Size]byte
	nodes     []methods.MemoryGraphNode
	edges     []methods.MemoryGraphEdge
	proof     *memory.GraphReadSnapshot
	truncated bool
}

func snapshotMemoryGraph(page memory.GraphPage) (*memoryGraphSnapshot, error) {
	wirePage := methods.ProjectMemoryGraph(page)
	g := &memoryGraphSnapshot{nodes: wirePage.Nodes, edges: wirePage.Edges, proof: page.Snapshot, truncated: wirePage.Truncated}
	wire, err := json.Marshal(wirePage)
	if err != nil {
		return nil, errMemoryEditorUnavailable
	}
	heads := page.Snapshot.HeadDigest()
	g.view = sha256.Sum256(append(wire, heads[:]...))
	return g, nil
}

func (h controlRPCHandler) handleMemoryGraph(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	return h.handleMemoryGraphWithWorkspace(ctx, in, h.memoryWorkspaceID)
}

func (h controlRPCHandler) handleMemoryGraphWithWorkspace(ctx context.Context, in nostruntime.ControlRPCInbound, lookup func(state.ConfigDoc, string) string) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	req, err := methods.DecodeMemoryGraphParams(in.Params)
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
	if memoryValue(req.IncludeProposed, false) && !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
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
		out.Result = methods.MemoryGraphResult{Nodes: []methods.MemoryGraphNode{}, Edges: []methods.MemoryGraphEdge{}}
		return out, nil
	}
	conn, ok := gatewayws.ConnectionIDFromContext(ctx)
	cache, _ := ctx.Value(memoryRecentCacheKey{}).(*memoryRecentCache)
	if !ok || cache == nil {
		return out, errMemoryEditorUnavailable
	}
	q := req.GraphQuery()
	binding, err := json.Marshal(struct {
		Method, Conn, Agent, Credential string
		Shared                          bool
		Principal                       gatewayws.ControlPrincipal
		Query                           memory.GraphQuery
	}{methods.MethodMemoryGraphGet, conn, agent, p.DeviceCredentialID, p.SharedTokenAuthenticated, p, q})
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	codec, err := memoryCursorCipher()
	if err != nil {
		return out, errMemoryEditorUnavailable
	}
	var s *memoryRecentSnapshot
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
		s = cache.get(conn, cur.Snapshot)
		if s == nil || s.graph == nil {
			return out, errMemoryCursorStale
		}
		offset = cur.Offset
	} else {
		cache.get(conn, "")
		s = &memoryRecentSnapshot{id: memory.NewMemoryRecordID(), expires: cache.now().Add(memoryRecentTTL)}
	}
	access, workspaceCurrent := h.bindGatewayMemoryAccess(ctx, p, agent, lookup, true)
	var page memory.GraphPage
	endRead := graphtrace.Start(ctx, "read_graph")
	if s.graph == nil {
		page, err = memory.ReadMemoryGraphCursor(ctx, h.deps.memoryIndex, q, access, nil)
	} else {
		if offset >= len(s.graph.nodes)+len(s.graph.edges) || s.graph.proof.Expired(time.Now()) {
			cache.remove(conn, s)
			return out, errMemoryCursorStale
		}
		page, err = memory.ReadMemoryGraphCursor(ctx, h.deps.memoryIndex, q, access, s.graph.proof)
	}
	endRead()
	if err != nil {
		if req.Cursor != nil && errors.Is(err, memory.ErrGraphReadChanged) {
			cache.remove(conn, s)
		}
		return out, memoryGraphError(err, req.Cursor != nil)
	}
	endProjection := graphtrace.Start(ctx, "project_snapshot")
	current, err := snapshotMemoryGraph(page)
	endProjection()
	if err != nil {
		return out, err
	}
	if s.graph == nil {
		s.graph = current
	} else if s.graph.view != current.view {
		cache.remove(conn, s)
		return out, errMemoryCursorStale
	}
	endPagination := graphtrace.Start(ctx, "paginate")
	result, err := pageMemoryGraph(s.graph.nodes, s.graph.edges, s.graph.truncated, offset, memoryValue(req.Limit, methods.MemoryGraphDefaultLimit), gatewayws.ResponsePayloadBudget(ctx), codec, binding, s.id)
	endPagination()
	if err != nil {
		return out, err
	}
	// The filesystem lookup may block. Run it before the final live graph
	// proof so changes (notably a forget) made during the lookup cannot leak.
	if !workspaceCurrent() {
		if req.Cursor != nil {
			cache.remove(conn, s)
		}
		return out, memoryGraphError(memory.ErrGraphReadChanged, req.Cursor != nil)
	}
	endRevalidate := graphtrace.Start(ctx, "revalidate")
	err = memory.RevalidateMemoryGraph(ctx, h.deps.memoryIndex, s.graph.proof, access)
	endRevalidate()
	if err != nil {
		if req.Cursor != nil && errors.Is(err, memory.ErrGraphReadChanged) {
			cache.remove(conn, s)
		}
		return out, memoryGraphError(err, req.Cursor != nil)
	}
	if !cache.now().Before(s.expires) || s.graph.proof.Expired(time.Now()) || !h.canReadPrivateMemory(p) {
		if req.Cursor != nil {
			cache.remove(conn, s)
		}
		return out, memoryGraphError(memory.ErrGraphReadChanged, req.Cursor != nil)
	}
	if result.NextCursor != "" && req.Cursor == nil {
		cache.put(ctx, conn, s)
	}
	out.Result = result
	return out, nil
}

func pageMemoryGraph(nodes []methods.MemoryGraphNode, edges []methods.MemoryGraphEdge, truncated bool, offset, limit, budget int, codec cipher.AEAD, binding []byte, id string) (methods.MemoryGraphResult, error) {
	result := methods.MemoryGraphResult{Nodes: []methods.MemoryGraphNode{}, Edges: []methods.MemoryGraphEdge{}, Truncated: truncated}
	raw, err := json.Marshal(result)
	if err != nil {
		return result, errMemoryEditorUnavailable
	}
	size := len(raw)
	if size >= budget {
		return result, errMemoryResourceLimit
	}
	seen := make(map[methods.MemoryGraphRef]bool)
	count := len(nodes) + len(edges)
	for i := offset; i < count && i-offset < limit; i++ {
		var adding []methods.MemoryGraphNode
		var edge *methods.MemoryGraphEdge
		if i < len(nodes) {
			adding = append(adding, nodes[i])
		} else {
			edge = &edges[i-len(nodes)]
			for _, ref := range []methods.MemoryGraphRef{edge.Source, edge.Target} {
				if !seen[ref] {
					adding = append(adding, methods.MemoryGraphNode{MemoryGraphRef: ref})
				}
			}
		}
		extra := 0
		for j, v := range adding {
			b, err := json.Marshal(v)
			if err != nil {
				return result, errMemoryEditorUnavailable
			}
			extra += len(b)
			if len(result.Nodes)+j > 0 {
				extra++
			}
		}
		if edge != nil {
			b, err := json.Marshal(edge)
			if err != nil {
				return result, errMemoryEditorUnavailable
			}
			extra += len(b)
			if len(result.Edges) > 0 {
				extra++
			}
		}
		cursor := ""
		wireSize := size + extra
		if i+1 < count {
			cur, _ := json.Marshal(memoryRecentCursor{Snapshot: id, Offset: i + 1})
			cursor = base64.RawURLEncoding.EncodeToString(codec.Seal(nil, nil, cur, binding))
			wireSize += len(`,"nextCursor":""`) + len(cursor)
		}
		if wireSize >= budget {
			if i == offset {
				return result, errMemoryResourceLimit
			}
			break
		}
		size += extra
		for _, v := range adding {
			seen[v.MemoryGraphRef] = true
		}
		result.Nodes = append(result.Nodes, adding...)
		if edge != nil {
			result.Edges = append(result.Edges, *edge)
		}
		result.NextCursor = cursor
	}
	return result, nil
}

func (h controlRPCHandler) handleMemoryGraphMutation(ctx context.Context, in nostruntime.ControlRPCInbound, method string) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	var agentID *string
	var link memory.GraphLinkEdit
	var entity memory.GraphEntityEdit
	var forget methods.MemoryRecordForgetRequest
	switch method {
	case methods.MethodMemoryRecordForget:
		var err error
		forget, err = methods.DecodeMemoryRecordForgetParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = forget.AgentID
	case methods.MethodMemoryLinkPut:
		r, err := methods.DecodeMemoryLinkPutParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		link = r.GraphEdit()
	case methods.MethodMemoryLinkRemove:
		r, err := methods.DecodeMemoryLinkRemoveParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		link = r.GraphEdit()
	case methods.MethodMemoryEntityResolve:
		r, err := methods.DecodeMemoryEntityResolveParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		entity = r.GraphEdit()
	}
	if _, ok := gatewayws.ConnectionIDFromContext(ctx); !ok {
		return out, errMemoryEditorForbidden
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
	agent, err := h.resolveMemoryAgent(strings.TrimSpace(memoryValue(agentID, "")))
	if err != nil {
		return out, invalidMemoryRequest{err}
	}
	actor := memory.GraphActor{ID: "operator:" + p.Method + ":" + identity, Admin: true, ManualOperator: true, AgentID: agent}
	a := h.gatewayMemoryAccess(ctx, p, agent)
	if method == methods.MethodMemoryRecordForget {
		lineage, retired, err := memory.ForgetMemoryVersion(ctx, h.deps.memoryIndex, a, actor, forget.ID, memoryValue(forget.ExpectedRevision, ""))
		if err != nil {
			return out, memoryGraphError(err, false)
		}
		out.Result = methods.MemoryRecordForgetResult{ID: forget.ID, LineageID: lineage, LineageForgotten: retired}
	} else if method == methods.MethodMemoryEntityResolve {
		d, id, err := memory.EditMemoryEntity(ctx, h.deps.memoryIndex, a, actor, entity)
		if err != nil {
			return out, memoryGraphError(err, false)
		}
		out.Result = methods.MemoryEntityResolveResult{DecisionID: d.ID, Changed: len(d.Changes), EntityID: id}
	} else {
		e, err := memory.EditMemoryLink(ctx, h.deps.memoryIndex, a, actor, link)
		if err != nil {
			return out, memoryGraphError(err, false)
		}
		if link.Remove {
			out.Result = methods.MemoryLinkRemoveResult{ID: e.Revision.LinkID, Revision: e.Revision.RevisionID, Removed: true}
		} else {
			out.Result = methods.MemoryLinkPutResult{Edge: methods.ProjectMemoryGraphEdge(e)}
		}
	}
	return out, nil
}
