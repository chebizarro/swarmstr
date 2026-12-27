package methods

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type MemoryGraphRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
type MemoryGraphRequest struct {
	AgentID         *string         `json:"agentId,omitempty"`
	Root            *MemoryGraphRef `json:"root,omitempty"`
	History         *bool           `json:"history,omitempty"`
	Depth           *int            `json:"depth,omitempty"`
	Scopes          []string        `json:"scopes,omitempty"`
	Types           []string        `json:"types,omitempty"`
	Tags            []string        `json:"tags,omitempty"`
	LinkTypes       []string        `json:"linkTypes,omitempty"`
	IncludeProposed *bool           `json:"includeProposed,omitempty"`
	Limit           *int            `json:"limit,omitempty"`
	Cursor          *string         `json:"cursor,omitempty"`
}
type MemoryGraphNode struct {
	MemoryGraphRef
	Record     any     `json:"record,omitempty"` // MemoryRecordSummary or MemoryRecordDetail.
	History    bool    `json:"history,omitempty"`
	EntityType string  `json:"entityType,omitempty"`
	Label      *string `json:"label,omitempty"`
}
type MemoryEdgeProvenance struct {
	Kind              string   `json:"kind"`
	Actor             string   `json:"actor"`
	Model             string   `json:"model,omitempty"`
	Evidence          []string `json:"evidence"`
	EvidenceCount     int      `json:"evidence_count"`
	EvidenceTruncated bool     `json:"evidence_truncated"`
}
type MemoryGraphEdge struct {
	ID         string               `json:"id"`
	Revision   string               `json:"revision"`
	Source     MemoryGraphRef       `json:"source"`
	Target     MemoryGraphRef       `json:"target"`
	Type       string               `json:"type"`
	State      string               `json:"state"`
	Confidence float64              `json:"confidence"`
	ValidFrom  *time.Time           `json:"validFrom,omitempty"`
	ValidUntil *time.Time           `json:"validUntil,omitempty"`
	Provenance MemoryEdgeProvenance `json:"provenance"`
}
type MemoryGraphResult struct {
	Nodes      []MemoryGraphNode `json:"nodes"`
	Edges      []MemoryGraphEdge `json:"edges"`
	NextCursor string            `json:"nextCursor,omitempty"`
	Truncated  bool              `json:"truncated"`
}
type MemoryLinkEvidenceRequest struct {
	AgentID         *string `json:"agentId,omitempty"`
	LinkID          string  `json:"linkId"`
	IncludeProposed *bool   `json:"includeProposed,omitempty"`
	Limit           *int    `json:"limit,omitempty"`
	Cursor          *string `json:"cursor,omitempty"`
}
type MemoryLinkEvidenceItem struct {
	VersionID string `json:"version_id"`
	RecordID  string `json:"record_id"`
	Role      string `json:"role"`
}
type MemoryLinkEvidenceResult struct {
	Items      []MemoryLinkEvidenceItem `json:"items"`
	NextCursor string                   `json:"nextCursor,omitempty"`
}

func DecodeMemoryLinkEvidenceParams(raw json.RawMessage) (MemoryLinkEvidenceRequest, error) {
	var req MemoryLinkEvidenceRequest
	if err := decodeMemoryEditorParams(MethodMemoryLinkEvidence, raw, &req, "agentId", "linkId", "includeProposed", "limit", "cursor"); err != nil {
		return req, err
	}
	req.LinkID = strings.TrimSpace(req.LinkID)
	if req.LinkID == "" || blankMemorySelector(req.AgentID) || blankMemorySelector(req.Cursor) ||
		(req.Limit != nil && (*req.Limit < 1 || *req.Limit > 200)) {
		return req, fmt.Errorf("invalid memory link evidence selectors")
	}
	return req, nil
}

type MemoryLinkPutRequest struct {
	AgentID          *string    `json:"agentId,omitempty"`
	SourceID         *string    `json:"sourceId,omitempty"`
	TargetID         *string    `json:"targetId,omitempty"`
	Type             *string    `json:"type,omitempty"`
	ID               *string    `json:"id,omitempty"`
	ExpectedRevision *string    `json:"expectedRevision,omitempty"`
	Confidence       *float64   `json:"confidence,omitempty"`
	ValidFrom        *time.Time `json:"validFrom,omitempty"`
	ValidUntil       *time.Time `json:"validUntil,omitempty"`
	Review           *string    `json:"review,omitempty"`
}
type MemoryLinkPutResult struct {
	Edge MemoryGraphEdge `json:"edge"`
}
type MemoryLinkRemoveRequest struct {
	AgentID          *string `json:"agentId,omitempty"`
	ID               string  `json:"id"`
	ExpectedRevision string  `json:"expectedRevision"`
}
type MemoryLinkRemoveResult struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Removed  bool   `json:"removed"`
}
type MemoryAssignmentSelector struct {
	MentionID        string `json:"mentionId"`
	ExpectedRevision string `json:"expectedRevision"`
}
type MemoryEntityResolveRequest struct {
	AgentID        *string                    `json:"agentId,omitempty"`
	Operation      string                     `json:"operation"`
	Assignments    []MemoryAssignmentSelector `json:"assignments,omitempty"`
	TargetEntityID *string                    `json:"targetEntityId,omitempty"`
	DecisionID     *string                    `json:"decisionId,omitempty"`
}
type MemoryEntityResolveResult struct {
	DecisionID string `json:"decisionId"`
	Changed    int    `json:"changed"`
	EntityID   string `json:"entityId,omitempty"`
}

var memoryEditableLinkTypes = []string{"related_to", "supports", "refines", "part_of", "caused_by", "contradicts"}
var memoryGraphLinkTypes = append(slices.Clone(memoryEditableLinkTypes), "supersedes", "derived_from", "mentions")

func DecodeMemoryGraphParams(raw json.RawMessage) (MemoryGraphRequest, error) {
	var req MemoryGraphRequest
	var nested struct {
		Root json.RawMessage `json:"root"`
	}
	if err := decodeMemoryEditorParams(MethodMemoryGraphGet, raw, &req, "agentId", "root", "history", "depth", "scopes", "types", "tags", "linkTypes", "includeProposed", "limit", "cursor"); err != nil {
		return req, err
	}
	_ = json.Unmarshal(raw, &nested)
	if req.Root != nil {
		if err := decodeMemoryEditorParams(MethodMemoryGraphGet, nested.Root, req.Root, "kind", "id"); err != nil {
			return req, err
		}
		req.Root.ID = strings.TrimSpace(req.Root.ID)
		if !slices.Contains([]string{"record", "lineage", "entity"}, req.Root.Kind) || req.Root.ID == "" {
			return req, fmt.Errorf("invalid memory graph root")
		}
	}
	if blankMemorySelector(req.AgentID) || blankMemorySelector(req.Cursor) ||
		(req.Depth != nil && (*req.Depth < 1 || *req.Depth > 3)) || (req.Limit != nil && (*req.Limit < 1 || *req.Limit > 200)) ||
		!validMemorySelectors(req.Scopes, memoryEditorScopes) || !validMemorySelectors(req.Types, memoryEditorTypes) || !validMemorySelectors(req.Tags, nil) || !validMemorySelectors(req.LinkTypes, memoryGraphLinkTypes) {
		return req, fmt.Errorf("invalid memory graph selectors")
	}
	if req.History != nil && *req.History && (req.Root == nil || req.Root.Kind == "entity" || req.Depth != nil || req.Scopes != nil || req.Types != nil || req.Tags != nil || req.LinkTypes != nil || req.IncludeProposed != nil) {
		return req, fmt.Errorf("invalid memory graph history selectors")
	}
	return req, nil
}
func DecodeMemoryLinkPutParams(raw json.RawMessage) (MemoryLinkPutRequest, error) {
	var r MemoryLinkPutRequest
	if err := decodeMemoryEditorParams(MethodMemoryLinkPut, raw, &r, "agentId", "sourceId", "targetId", "type", "id", "expectedRevision", "confidence", "validFrom", "validUntil", "review"); err != nil {
		return r, err
	}
	bad := blankMemorySelector(r.AgentID) || (r.Confidence != nil && (*r.Confidence < 0 || *r.Confidence > 1)) || (r.ValidFrom != nil && r.ValidUntil != nil && !r.ValidFrom.Before(*r.ValidUntil))
	if r.ID == nil {
		bad = bad || r.ExpectedRevision != nil || r.Review != nil || r.SourceID == nil || r.TargetID == nil || blankMemorySelector(r.SourceID) || blankMemorySelector(r.TargetID) || r.Type == nil || !slices.Contains(memoryEditableLinkTypes, *r.Type)
	} else {
		bad = bad || blankMemorySelector(r.ID) || r.ExpectedRevision == nil || blankMemorySelector(r.ExpectedRevision) || r.SourceID != nil || r.TargetID != nil || r.Type != nil || (r.Review != nil && *r.Review != "active" && *r.Review != "rejected")
	}
	if bad {
		return r, fmt.Errorf("invalid memory link put selectors or attributes")
	}
	return r, nil
}
func DecodeMemoryLinkRemoveParams(raw json.RawMessage) (MemoryLinkRemoveRequest, error) {
	var r MemoryLinkRemoveRequest
	if err := decodeMemoryEditorParams(MethodMemoryLinkRemove, raw, &r, "agentId", "id", "expectedRevision"); err != nil {
		return r, err
	}
	r.ID, r.ExpectedRevision = strings.TrimSpace(r.ID), strings.TrimSpace(r.ExpectedRevision)
	if blankMemorySelector(r.AgentID) || r.ID == "" || r.ExpectedRevision == "" {
		return r, fmt.Errorf("invalid memory link remove selectors")
	}
	return r, nil
}
func DecodeMemoryEntityResolveParams(raw json.RawMessage) (MemoryEntityResolveRequest, error) {
	var r MemoryEntityResolveRequest
	if err := decodeMemoryEditorParams(MethodMemoryEntityResolve, raw, &r, "agentId", "operation", "assignments", "targetEntityId", "decisionId"); err != nil {
		return r, err
	}
	bad := blankMemorySelector(r.AgentID)
	switch r.Operation {
	case "undo":
		bad = bad || r.Assignments != nil || r.TargetEntityID != nil || r.DecisionID == nil || blankMemorySelector(r.DecisionID)
	case "merge", "split":
		bad = bad || len(r.Assignments) == 0 || len(r.Assignments) > 200 || r.DecisionID != nil || (r.Operation == "merge") != (r.TargetEntityID != nil) || blankMemorySelector(r.TargetEntityID)
	default:
		bad = true
	}
	if bad {
		return r, fmt.Errorf("invalid memory entity resolution selectors")
	}
	var nested struct {
		Assignments []json.RawMessage `json:"assignments"`
	}
	_ = json.Unmarshal(raw, &nested)
	seen := map[string]bool{}
	for i, raw := range nested.Assignments {
		a := &r.Assignments[i]
		if err := decodeMemoryEditorParams(MethodMemoryEntityResolve, raw, a, "mentionId", "expectedRevision"); err != nil {
			return r, err
		}
		a.MentionID, a.ExpectedRevision = strings.TrimSpace(a.MentionID), strings.TrimSpace(a.ExpectedRevision)
		if a.MentionID == "" || a.ExpectedRevision == "" || seen[a.MentionID] {
			return r, fmt.Errorf("invalid memory entity assignment")
		}
		seen[a.MentionID] = true
	}
	return r, nil
}
