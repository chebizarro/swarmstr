package methods

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"metiq/internal/memory"
)

const NativeMemoryProvider = "metiq"
const MemoryGraphDefaultLimit = 50

func (r MemoryGraphRequest) GraphQuery() memory.GraphQuery {
	normalize := func(in []string) []string {
		out := make([]string, len(in))
		for i, v := range in {
			out[i] = strings.ToLower(strings.TrimSpace(v))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	q := memory.GraphQuery{Depth: 1, Records: memory.GraphRecordFilter{Scopes: normalize(r.Scopes), Types: normalize(r.Types), Tags: normalize(r.Tags)}}
	if r.Depth != nil {
		q.Depth = *r.Depth
	}
	q.History = r.History != nil && *r.History
	q.IncludeProposed = r.IncludeProposed != nil && *r.IncludeProposed
	if r.Root != nil {
		q.RootKind, q.RootID = r.Root.Kind, r.Root.ID
	}
	for _, k := range normalize(r.LinkTypes) {
		q.LinkKinds = append(q.LinkKinds, memory.LinkKind(k))
	}
	return q
}

func (r MemoryLinkPutRequest) GraphEdit() memory.GraphLinkEdit {
	value := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	return memory.GraphLinkEdit{ID: value(r.ID), ExpectedRevision: value(r.ExpectedRevision), Source: value(r.SourceID), Target: value(r.TargetID), Kind: memory.LinkKind(value(r.Type)), Confidence: r.Confidence, ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil, Review: memory.LinkState(value(r.Review))}
}

func (r MemoryLinkRemoveRequest) GraphEdit() memory.GraphLinkEdit {
	return memory.GraphLinkEdit{ID: r.ID, ExpectedRevision: r.ExpectedRevision, Remove: true}
}

func (r MemoryEntityResolveRequest) GraphEdit() memory.GraphEntityEdit {
	out := memory.GraphEntityEdit{Operation: memory.EntityDecisionOperation(r.Operation)}
	if r.TargetEntityID != nil {
		out.Target = *r.TargetEntityID
	}
	if r.DecisionID != nil {
		out.Decision = *r.DecisionID
	}
	for _, a := range r.Assignments {
		out.Assignments = append(out.Assignments, memory.GraphAssignmentEdit{Mention: a.MentionID, ExpectedRevision: a.ExpectedRevision})
	}
	return out
}

func ProjectMemoryGraph(page memory.GraphPage) MemoryGraphResult {
	out := MemoryGraphResult{Nodes: make([]MemoryGraphNode, 0, len(page.Nodes)), Edges: make([]MemoryGraphEdge, 0, len(page.Edges)), Truncated: page.Truncated}
	for _, n := range page.Nodes {
		out.Nodes = append(out.Nodes, ProjectMemoryGraphNode(n))
	}
	for _, edge := range page.Edges {
		out.Edges = append(out.Edges, ProjectMemoryGraphEdge(edge))
	}
	return out
}

func MemoryRecordReference(r memory.MemoryRecord) MemoryReference {
	return MemoryReference{ProviderID: NativeMemoryProvider, ID: r.ID, Revision: fmt.Sprintf("%x", sha256.Sum256([]byte(r.Text)))}
}

func ProjectMemorySummary(r memory.MemoryRecord) MemoryRecordSummary {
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
	return MemoryRecordSummary{ID: r.ID, LineageID: r.LineageID, Type: r.Type, Scope: r.Scope,
		Subject: clip(r.Subject, 256), Summary: clip(r.Summary, 512), Tags: tags, UpdatedAt: r.UpdatedAt, Reference: MemoryRecordReference(r)}
}

func ProjectMemoryDetail(r memory.MemoryRecord) MemoryRecordDetail {
	return MemoryRecordDetail{
		MemoryRecordSummary: ProjectMemorySummary(r), Confidence: r.Confidence, Pinned: r.Pinned,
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

func graphWireRef(r memory.GraphNodeRef) MemoryGraphRef {
	return MemoryGraphRef{Kind: r.Kind, ID: r.ID}
}
func ProjectMemoryGraphNode(n memory.GraphNodeView) MemoryGraphNode {
	v := MemoryGraphNode{MemoryGraphRef: graphWireRef(n.Ref)}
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
			v.Record = ProjectMemoryDetail(n.Record)
		} else {
			v.Record = ProjectMemorySummary(n.Record)
		}
	}
	return v
}
func ProjectMemoryGraphEdge(e memory.GraphLinkView) MemoryGraphEdge {
	r := e.Revision
	return MemoryGraphEdge{ID: r.LinkID, Revision: r.RevisionID, Source: graphWireRef(e.Source), Target: graphWireRef(e.Target), Type: string(e.Kind), State: string(r.State), Confidence: r.Confidence,
		ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil, Provenance: MemoryEdgeProvenance{Kind: string(r.Provenance.SourceClass), Actor: r.Provenance.ActorID, Model: r.Provenance.Model, Evidence: append([]string{}, e.EvidenceIDs...), EvidenceCount: e.EvidenceCount, EvidenceTruncated: e.EvidenceCount > len(e.EvidenceIDs)}}
}
