package methods

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ParentSessionID is the parent conversation key used by the agent runtime.
type SubagentsListRequest struct {
	ParentSessionID string `json:"parent_session_id"`
}

type SubagentsStopRequest struct {
	SubagentsListRequest
	RunID      string `json:"run_id"`
	Generation int    `json:"generation"`
}

type SubagentsSteerRequest struct {
	SubagentsStopRequest
	Text     string `json:"text"`
	Priority string `json:"priority,omitempty"`
}

func (r *SubagentsListRequest) validate() error {
	r.ParentSessionID = strings.TrimSpace(r.ParentSessionID)
	if r.ParentSessionID == "" || len(r.ParentSessionID) > 512 {
		return fmt.Errorf("parent_session_id must contain 1–512 bytes")
	}
	return nil
}

func (r *SubagentsStopRequest) validate() error {
	if err := r.SubagentsListRequest.validate(); err != nil {
		return err
	}
	r.RunID = strings.TrimSpace(r.RunID)
	if r.RunID == "" || len(r.RunID) > 256 || r.Generation <= 0 {
		return fmt.Errorf("run_id and a positive generation are required")
	}
	return nil
}

func DecodeSubagentsListParams(raw json.RawMessage) (SubagentsListRequest, error) {
	r, err := decodeMethodParams[SubagentsListRequest](raw)
	if err == nil {
		err = r.validate()
	}
	return r, err
}

func DecodeSubagentsStopParams(raw json.RawMessage) (SubagentsStopRequest, error) {
	r, err := decodeMethodParams[SubagentsStopRequest](raw)
	if err == nil {
		err = r.validate()
	}
	return r, err
}

func DecodeSubagentsSteerParams(raw json.RawMessage) (SubagentsSteerRequest, error) {
	r, err := decodeMethodParams[SubagentsSteerRequest](raw)
	if err != nil {
		return r, err
	}
	if err := r.SubagentsStopRequest.validate(); err != nil {
		return r, err
	}
	if strings.TrimSpace(r.Text) == "" || len(r.Text) > 64<<10 {
		return r, fmt.Errorf("text must contain 1–65536 bytes")
	}
	if r.Priority == "" {
		r.Priority = "urgent"
	}
	if r.Priority != "urgent" && r.Priority != "normal" {
		return r, fmt.Errorf("priority must be urgent or normal")
	}
	return r, nil
}
