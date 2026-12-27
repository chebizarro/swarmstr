package toolbuiltin

import (
	"context"
	"encoding/json"
	"fmt"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/memory"
)

var graphSelectors = map[string]string{"root": "root", "history": "history", "depth": "depth", "scopes": "scopes", "types": "types", "tags": "tags", "link_types": "linkTypes", "limit": "limit"}
var linkPutSelectors = map[string]string{"id": "id", "expected_revision": "expectedRevision", "source_id": "sourceId", "target_id": "targetId", "type": "type", "confidence": "confidence", "valid_from": "validFrom", "valid_until": "validUntil"}
var linkRemoveSelectors = map[string]string{"id": "id", "expected_revision": "expectedRevision"}

var MemoryGraphDef = graphToolDef("memory_graph", "Read one page of visible memory graph entries. Narrow by root, depth, link types or record filters if truncated. Omission counts include only visible entries observed before the traversal stopped.", map[string]any{
	"root":    map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "id"}, "properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"record", "lineage", "entity"}}, "id": map[string]any{"type": "string"}}},
	"history": map[string]any{"type": "boolean", "description": "Show version history for a record or lineage root; do not combine with filters or depth."},
	"depth":   map[string]any{"type": "integer", "minimum": 1, "maximum": 3},
	"scopes":  graphStringArray(), "types": graphStringArray(), "tags": graphStringArray(), "link_types": graphStringArray(),
	"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": methods.MemoryGraphDefaultLimit},
})

var MemoryLinkPutDef = graphToolDef("memory_link_put", "Create an explicit link between visible lineage IDs in one partition; or update your own link by id and expected_revision. Cannot review proposals.", map[string]any{
	"id": graphString(), "expected_revision": graphString(), "source_id": graphString(), "target_id": graphString(),
	"type":       map[string]any{"type": "string", "enum": []string{"related_to", "supports", "refines", "part_of", "caused_by", "contradicts"}},
	"confidence": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
	"valid_from": map[string]any{"type": "string", "format": "date-time"}, "valid_until": map[string]any{"type": "string", "format": "date-time"},
})

var MemoryLinkRemoveDef = graphToolDef("memory_link_remove", "Remove your own explicit link with its expected revision.", map[string]any{"id": graphString(), "expected_revision": graphString()}, "id", "expected_revision")

func graphString() map[string]any { return map[string]any{"type": "string"} }
func graphStringArray() map[string]any {
	return map[string]any{"type": "array", "items": graphString()}
}

func graphToolDef(name, description string, props map[string]any, required ...string) agent.ToolDefinition {
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	return agent.ToolDefinition{Name: name, Description: description, InputJSONSchema: schema}
}

// Translate only closed tool arguments, then reuse the gateway validators.
// In particular identity, provenance, approval, and cursors aren't selectors.
func graphToolArgs(args map[string]any, selectors map[string]string) (json.RawMessage, error) {
	raw := make(map[string]any, len(args))
	for k, v := range args {
		to, ok := selectors[k]
		if !ok {
			return nil, fmt.Errorf("invalid memory tool argument %q", k)
		}
		raw[to] = v
	}
	return json.Marshal(raw)
}

type agentGraphResult struct {
	methods.MemoryGraphResult
	Omitted memory.GraphOmittedCounts `json:"omitted"`
}

func MemoryGraphTool(store memory.Store) agent.ToolFunc {
	return func(ctx context.Context, args map[string]any) (string, error) {
		raw, err := graphToolArgs(args, graphSelectors)
		if err != nil {
			return "", err
		}
		req, err := methods.DecodeMemoryGraphParams(raw)
		if err != nil {
			return "", err
		}
		limit := methods.MemoryGraphDefaultLimit
		if req.Limit != nil {
			if *req.Limit > limit {
				return "", fmt.Errorf("memory_graph: limit exceeds %d", limit)
			}
			limit = *req.Limit
		}
		p, err := memory.ReadAgentMemoryGraph(ctx, store, req.GraphQuery())
		if err != nil {
			return "", err
		}
		full := methods.ProjectMemoryGraph(p)
		n := min(limit, len(full.Nodes))
		edgeLimit := limit - n
		visible := map[methods.MemoryGraphRef]bool{}
		for _, v := range full.Nodes[:n] {
			visible[v.MemoryGraphRef] = true
		}
		out := agentGraphResult{MemoryGraphResult: methods.MemoryGraphResult{Nodes: full.Nodes[:n], Edges: make([]methods.MemoryGraphEdge, 0, edgeLimit)}, Omitted: p.ObservedOmissions}
		for _, e := range full.Edges {
			out.Omitted.Evidence += e.Provenance.EvidenceCount
			if len(out.Edges) < edgeLimit && visible[e.Source] && visible[e.Target] {
				out.Edges = append(out.Edges, e)
				out.Omitted.Evidence -= len(e.Provenance.Evidence)
			}
		}
		out.Omitted.Nodes += len(full.Nodes) - n
		out.Omitted.Edges += len(full.Edges) - len(out.Edges)
		out.Truncated = full.Truncated || out.Omitted.Nodes+out.Omitted.Edges+out.Omitted.Evidence > 0
		return boundedAgentGraphJSON(out)
	}
}

func boundedAgentGraphJSON(out agentGraphResult) (string, error) {
	const maxBytes = 1 << 20 // Default gateway response ceiling.
	for {
		b, err := json.Marshal(out)
		if err != nil {
			return "", err
		}
		if len(b) <= maxBytes {
			return string(b), nil
		}
		out.Truncated = true
		if n := len(out.Edges); n != 0 {
			out.Omitted.Edges++
			out.Omitted.Evidence += len(out.Edges[n-1].Provenance.Evidence)
			out.Edges = out.Edges[:n-1]
		} else if n := len(out.Nodes); n > 1 {
			out.Omitted.Nodes++
			out.Nodes = out.Nodes[:n-1]
		} else {
			return "", memory.ErrGraphResourceLimit
		}
	}
}

func MemoryLinkPutTool(store memory.Store) agent.ToolFunc {
	return func(ctx context.Context, args map[string]any) (string, error) {
		raw, err := graphToolArgs(args, linkPutSelectors)
		if err != nil {
			return "", err
		}
		req, err := methods.DecodeMemoryLinkPutParams(raw)
		if err != nil {
			return "", err
		}
		e, err := memory.EditAgentMemoryLink(ctx, store, req.GraphEdit())
		if err != nil {
			return "", err
		}
		return memoryToolJSON(methods.MemoryLinkPutResult{Edge: methods.ProjectMemoryGraphEdge(e)})
	}
}

func MemoryLinkRemoveTool(store memory.Store) agent.ToolFunc {
	return func(ctx context.Context, args map[string]any) (string, error) {
		raw, err := graphToolArgs(args, linkRemoveSelectors)
		if err != nil {
			return "", err
		}
		req, err := methods.DecodeMemoryLinkRemoveParams(raw)
		if err != nil {
			return "", err
		}
		e, err := memory.EditAgentMemoryLink(ctx, store, req.GraphEdit())
		if err != nil {
			return "", err
		}
		return memoryToolJSON(methods.MemoryLinkRemoveResult{ID: e.Revision.LinkID, Revision: e.Revision.RevisionID, Removed: true})
	}
}

func memoryToolJSON(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }
