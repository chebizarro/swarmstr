package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

func decodeClosedObject(method string, raw json.RawMessage, out any) error {
	raw = bytes.TrimSpace(raw)
	var fields map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &fields) != nil {
		return fmt.Errorf("invalid %s params: expected an object", method)
	}
	for name, v := range fields {
		if bytes.Equal(v, []byte("null")) {
			return fmt.Errorf("invalid %s params: %s cannot be null", method, name)
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("invalid %s params: %w", method, err)
	}
	return nil
}

type MemoryReference struct {
	ProviderID string `json:"providerId"`
	ID         string `json:"id"`
	Revision   string `json:"revision,omitempty"`
	Fragment   string `json:"fragment,omitempty"`
}

type MemoryProviderRequest struct {
	AgentID   string          `json:"agentId"`
	Reference MemoryReference `json:"reference"`
	From      int             `json:"from"`
	Lines     int             `json:"lines"`
	History   bool            `json:"history,omitempty"`
}

func DecodeMemoryProviderParams(method string, raw json.RawMessage) (MemoryProviderRequest, error) {
	var wire struct {
		AgentID   *string         `json:"agentId"`
		Reference json.RawMessage `json:"reference"`
		From      *int            `json:"from"`
		Lines     *int            `json:"lines"`
		History   *bool           `json:"history"`
	}
	var req MemoryProviderRequest
	if len(raw) == 0 && method == MethodMemoryStatus {
		raw = json.RawMessage(`{}`)
	}
	if method == MethodMemoryStatus {
		if err := decodeClosedObject(method, raw, &wire); err != nil {
			return req, err
		}
	} else if err := decodeMemoryEditorParams(method, raw, &wire, "agentId", "reference", "from", "lines", "history"); err != nil {
		return req, err
	}
	if wire.AgentID != nil {
		req.AgentID = strings.TrimSpace(*wire.AgentID)
		if req.AgentID == "" {
			return req, fmt.Errorf("invalid %s agentId", method)
		}
	}
	if method == MethodMemoryStatus {
		if wire.Reference != nil || wire.From != nil || wire.Lines != nil || wire.History != nil {
			return req, fmt.Errorf("invalid memory.status params")
		}
		return req, nil
	}
	var ref struct {
		ProviderID string  `json:"providerId"`
		ID         string  `json:"id"`
		Revision   *string `json:"revision"`
		Fragment   *string `json:"fragment"`
	}
	if wire.History != nil {
		req.History = *wire.History
	}
	if err := decodeMemoryEditorParams(method, wire.Reference, &ref, "providerId", "id", "revision", "fragment"); err != nil {
		return req, err
	}
	if strings.TrimSpace(ref.ProviderID) == "" || strings.TrimSpace(ref.ID) == "" {
		return req, fmt.Errorf("invalid memory.get reference: providerId and id are required")
	}
	req.Reference = MemoryReference{ProviderID: ref.ProviderID, ID: ref.ID}
	for _, f := range []struct {
		src  *string
		dest *string
	}{{ref.Revision, &req.Reference.Revision}, {ref.Fragment, &req.Reference.Fragment}} {
		if f.src != nil {
			if strings.TrimSpace(*f.src) == "" {
				return req, fmt.Errorf("invalid memory.get reference selector")
			}
			*f.dest = *f.src
		}
	}
	for _, f := range []struct {
		src  *int
		dest *int
	}{{wire.From, &req.From}, {wire.Lines, &req.Lines}} {
		if f.src != nil {
			if *f.src < 1 {
				return req, fmt.Errorf("invalid memory.get line range")
			}
			*f.dest = *f.src
		}
	}
	return req, nil
}
