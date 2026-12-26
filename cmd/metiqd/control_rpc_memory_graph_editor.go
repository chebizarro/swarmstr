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
	"unicode/utf8"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	nostruntime "metiq/internal/nostr/runtime"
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
func graphWireRef(r memory.GraphNodeRef) methods.MemoryGraphRef {
	return methods.MemoryGraphRef{Kind: r.Kind, ID: r.ID}
}
func graphWireNode(n memory.GraphNodeView) methods.MemoryGraphNode {
	v := methods.MemoryGraphNode{MemoryGraphRef: graphWireRef(n.Ref)}
	if n.Ref.Kind == "entity" {
		label := n.Label
		if utf8.RuneCountInString(label) > 256 {
			i := 0
			for off := range label {
				if i == 256 {
					label = label[:off]
					break
				}
				i++
			}
		}
		v.EntityType, v.Label = string(n.EntityType), &label
	} else {
		v.History = n.Ref.Kind == "record"
		if n.Detail {
			v.Record = memoryDetail(n.Record)
		} else {
			v.Record = memorySummary(n.Record)
		}
	}
	return v
}
func graphWireEdge(e memory.GraphLinkView) methods.MemoryGraphEdge {
	r := e.Revision
	return methods.MemoryGraphEdge{ID: r.LinkID, Revision: r.RevisionID, Source: graphWireRef(e.Source), Target: graphWireRef(e.Target), Type: string(e.Kind), State: string(r.State), Confidence: r.Confidence,
		ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil, Provenance: methods.MemoryEdgeProvenance{Kind: string(r.Provenance.SourceClass), Actor: r.Provenance.ActorID, Model: r.Provenance.Model, Evidence: append([]string{}, e.EvidenceIDs...), EvidenceCount: e.EvidenceCount, EvidenceTruncated: e.EvidenceCount > len(e.EvidenceIDs)}}
}

type memoryGraphSnapshot struct {
	view      [sha256.Size]byte
	nodes     []methods.MemoryGraphNode
	edges     []methods.MemoryGraphEdge
	proof     *memory.GraphReadSnapshot
	truncated bool
}

func snapshotMemoryGraph(page memory.GraphPage) (*memoryGraphSnapshot, error) {
	g := &memoryGraphSnapshot{nodes: make([]methods.MemoryGraphNode, 0, len(page.Nodes)), edges: make([]methods.MemoryGraphEdge, 0, len(page.Edges)), proof: page.Snapshot, truncated: page.Truncated}
	for _, n := range page.Nodes {
		g.nodes = append(g.nodes, graphWireNode(n))
	}
	for _, e := range page.Edges {
		g.edges = append(g.edges, graphWireEdge(e))
	}
	wire, err := json.Marshal(methods.MemoryGraphResult{Nodes: g.nodes, Edges: g.edges, Truncated: g.truncated})
	if err != nil {
		return nil, errMemoryEditorUnavailable
	}
	heads := page.Snapshot.HeadDigest()
	g.view = sha256.Sum256(append(wire, heads[:]...))
	return g, nil
}

func (h controlRPCHandler) handleMemoryGraph(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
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
	q := memory.GraphQuery{Depth: memoryValue(req.Depth, 1), History: memoryValue(req.History, false), IncludeProposed: memoryValue(req.IncludeProposed, false),
		Records: memory.GraphRecordFilter{Scopes: normalizedMemorySelectors(req.Scopes), Types: normalizedMemorySelectors(req.Types), Tags: normalizedMemorySelectors(req.Tags)}}
	if req.Root != nil {
		q.RootKind, q.RootID = req.Root.Kind, req.Root.ID
	}
	for _, k := range normalizedMemorySelectors(req.LinkTypes) {
		q.LinkKinds = append(q.LinkKinds, memory.LinkKind(k))
	}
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
	access := h.gatewayMemoryAccess(ctx, p, agent)
	var page memory.GraphPage
	if s.graph == nil {
		page, err = memory.ReadMemoryGraphCursor(ctx, h.deps.memoryIndex, q, access, nil)
	} else {
		if offset >= len(s.graph.nodes)+len(s.graph.edges) || s.graph.proof.Expired(time.Now()) {
			cache.remove(conn, s)
			return out, errMemoryCursorStale
		}
		page, err = memory.ReadMemoryGraphCursor(ctx, h.deps.memoryIndex, q, access, s.graph.proof)
	}
	if err != nil {
		if req.Cursor != nil && errors.Is(err, memory.ErrGraphReadChanged) {
			cache.remove(conn, s)
		}
		return out, memoryGraphError(err, req.Cursor != nil)
	}
	current, err := snapshotMemoryGraph(page)
	if err != nil {
		return out, err
	}
	if s.graph == nil {
		s.graph = current
	} else if s.graph.view != current.view {
		cache.remove(conn, s)
		return out, errMemoryCursorStale
	}
	result, err := pageMemoryGraph(s.graph.nodes, s.graph.edges, s.graph.truncated, offset, memoryValue(req.Limit, 50), gatewayws.ResponsePayloadBudget(ctx), codec, binding, s.id)
	if err != nil {
		return out, err
	}
	if err := memory.RevalidateMemoryGraph(ctx, h.deps.memoryIndex, s.graph.proof, access); err != nil {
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
	switch method {
	case methods.MethodMemoryLinkPut:
		r, err := methods.DecodeMemoryLinkPutParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		link = memory.GraphLinkEdit{ID: memoryValue(r.ID, ""), ExpectedRevision: memoryValue(r.ExpectedRevision, ""), Source: memoryValue(r.SourceID, ""), Target: memoryValue(r.TargetID, ""), Kind: memory.LinkKind(memoryValue(r.Type, "")), Confidence: r.Confidence, ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil, Review: memory.LinkState(memoryValue(r.Review, ""))}
	case methods.MethodMemoryLinkRemove:
		r, err := methods.DecodeMemoryLinkRemoveParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		link = memory.GraphLinkEdit{ID: r.ID, ExpectedRevision: r.ExpectedRevision, Remove: true}
	case methods.MethodMemoryEntityResolve:
		r, err := methods.DecodeMemoryEntityResolveParams(in.Params)
		if err != nil {
			return out, invalidMemoryRequest{err}
		}
		agentID = r.AgentID
		entity = memory.GraphEntityEdit{Operation: memory.EntityDecisionOperation(r.Operation), Target: memoryValue(r.TargetEntityID, ""), Decision: memoryValue(r.DecisionID, "")}
		for _, a := range r.Assignments {
			entity.Assignments = append(entity.Assignments, memory.GraphAssignmentEdit{Mention: a.MentionID, ExpectedRevision: a.ExpectedRevision})
		}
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
	if method == methods.MethodMemoryEntityResolve {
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
			out.Result = methods.MemoryLinkPutResult{Edge: graphWireEdge(e)}
		}
	}
	return out, nil
}
