package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type MemoryListRequest struct {
	AgentID *string  `json:"agentId,omitempty"`
	Scopes  []string `json:"scopes,omitempty"`
	Types   []string `json:"types,omitempty"`
	Tags    []string `json:"tags,omitempty"`
	Order   *string  `json:"order,omitempty"`
	Limit   *int     `json:"limit,omitempty"`
	Cursor  *string  `json:"cursor,omitempty"`
}

type MemoryPutRequest struct {
	AgentID    *string  `json:"agentId,omitempty"`
	ID         *string  `json:"id,omitempty"`
	Text       string   `json:"text"`
	Type       *string  `json:"type,omitempty"`
	Scope      *string  `json:"scope,omitempty"`
	Subject    *string  `json:"subject,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
	Pinned     *bool    `json:"pinned,omitempty"`
	Durable    *bool    `json:"durable,omitempty"`
}

type MemoryRecordSummary struct {
	ID        string          `json:"id"`
	LineageID string          `json:"lineageId"`
	Type      string          `json:"type"`
	Scope     string          `json:"scope"`
	Subject   string          `json:"subject"`
	Summary   string          `json:"summary"`
	Tags      []string        `json:"tags"`
	UpdatedAt time.Time       `json:"updatedAt"`
	Reference MemoryReference `json:"reference"`
}

type MemoryRecordDetail struct {
	MemoryRecordSummary
	Confidence float64    `json:"confidence"`
	Pinned     bool       `json:"pinned"`
	Durable    bool       `json:"durable"`
	ValidFrom  *time.Time `json:"validFrom,omitempty"`
	ValidUntil *time.Time `json:"validUntil,omitempty"`
	Origin     string     `json:"origin"`
	SourceKind string     `json:"sourceKind"`
	Tainted    bool       `json:"tainted"`
}

type MemoryListResult struct {
	Records    []MemoryRecordSummary `json:"records"`
	NextCursor string                `json:"nextCursor,omitempty"`
	Truncated  bool                  `json:"truncated,omitempty"`
}

type MemoryPutResult struct {
	Record     MemoryRecordDetail `json:"record"`
	PreviousID string             `json:"previousId,omitempty"`
}

type MemoryRecordForgetRequest struct {
	AgentID          *string `json:"agentId,omitempty"`
	ID               string  `json:"id"`
	ExpectedRevision *string `json:"expectedRevision,omitempty"`
}

type MemoryRecordForgetResult struct {
	ID               string `json:"id"`
	LineageID        string `json:"lineageId"`
	LineageForgotten bool   `json:"lineageForgotten"`
}

func DecodeMemoryRecordForgetParams(raw json.RawMessage) (MemoryRecordForgetRequest, error) {
	var req MemoryRecordForgetRequest
	if err := decodeMemoryEditorParams(MethodMemoryRecordForget, raw, &req, "agentId", "id", "expectedRevision"); err != nil {
		return req, err
	}
	if strings.TrimSpace(req.ID) == "" || blankMemorySelector(req.AgentID) || blankMemorySelector(req.ExpectedRevision) {
		return req, fmt.Errorf("invalid memory.record.forget selector")
	}
	req.ID = strings.TrimSpace(req.ID)
	return req, nil
}

var memoryEditorTypes = []string{"preference", "decision", "constraint", "fact", "episode", "tool_lesson", "summary", "artifact_ref", "feedback", "reference"}
var memoryEditorScopes = []string{"user", "project", "local", "session", "agent", "team"}

func DecodeMemoryListParams(raw json.RawMessage) (MemoryListRequest, error) {
	var req MemoryListRequest
	if err := decodeMemoryEditorParams(MethodMemoryList, raw, &req, "agentId", "scopes", "types", "tags", "order", "limit", "cursor"); err != nil {
		return req, err
	}
	if blankMemorySelector(req.AgentID) || blankMemorySelector(req.Cursor) || (req.Limit != nil && (*req.Limit < 1 || *req.Limit > 200)) {
		return req, fmt.Errorf("invalid memory.list selector or limit")
	}
	if req.Order != nil && *req.Order != "recent" && *req.Order != "lineage" {
		return req, fmt.Errorf("invalid memory.list order")
	}
	if !validMemorySelectors(req.Scopes, memoryEditorScopes) || !validMemorySelectors(req.Types, memoryEditorTypes) || !validMemorySelectors(req.Tags, nil) {
		return req, fmt.Errorf("invalid memory.list scopes, types or tags")
	}
	return req, nil
}

func DecodeMemoryPutParams(raw json.RawMessage) (MemoryPutRequest, error) {
	var req MemoryPutRequest
	if err := decodeMemoryEditorParams(MethodMemoryPut, raw, &req, "agentId", "id", "text", "type", "scope", "subject", "tags", "confidence", "pinned", "durable"); err != nil {
		return req, err
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" || blankMemorySelector(req.AgentID) || blankMemorySelector(req.ID) {
		return req, fmt.Errorf("invalid memory.put text, agentId or id")
	}
	if (req.Scope != nil && !slices.Contains(memoryEditorScopes, *req.Scope)) || (req.Type != nil && !slices.Contains(memoryEditorTypes, *req.Type)) ||
		(req.Confidence != nil && (*req.Confidence < 0 || *req.Confidence > 1)) || !validMemorySelectors(req.Tags, nil) {
		return req, fmt.Errorf("invalid memory.put scope, type, confidence or tags")
	}
	return req, nil
}

// encoding/json's struct decoder accepts case-insensitive aliases and duplicate
// keys. Neither is part of the editor's closed request contract.
func decodeMemoryEditorParams(method string, raw json.RawMessage, out any, allowed ...string) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') || !json.Valid(raw) {
		return fmt.Errorf("invalid %s params: expected an object", method)
	}
	seen := make(map[string]bool, len(allowed))
	for d.More() {
		tok, _ := d.Token()
		key, ok := tok.(string)
		if !ok || !slices.Contains(allowed, key) || seen[key] {
			return fmt.Errorf("invalid %s params: unknown or duplicate field", method)
		}
		seen[key] = true
		var field json.RawMessage
		if err := d.Decode(&field); err != nil || bytes.Equal(field, []byte("null")) {
			return fmt.Errorf("invalid %s params: invalid %s", method, key)
		}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid %s params: %w", method, err)
	}
	return nil
}

func blankMemorySelector(s *string) bool { return s != nil && strings.TrimSpace(*s) == "" }

func validMemorySelectors(values, allowed []string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == "" || (allowed != nil && !slices.Contains(allowed, v)) {
			return false
		}
	}
	return true
}
