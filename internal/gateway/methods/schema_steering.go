package methods

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"
)

const MaxChatInputRunID = 256

type SteeringRequest struct {
	SessionKey     string   `json:"sessionKey"`
	AgentID        *string  `json:"agentId"`
	SessionID      *string  `json:"sessionId"`
	RunID          *string  `json:"runId"`
	RetryQueued    *bool    `json:"retryQueued"`
	Message        *string  `json:"message"`
	IdempotencyKey *string  `json:"idempotencyKey"`
	InputID        *string  `json:"inputId"`
	InputIDs       []string `json:"inputIds"`
	Before         *int64   `json:"before"`
}

func DecodeSteeringParams(method string, raw json.RawMessage) (SteeringRequest, error) {
	var r SteeringRequest
	if err := decodeClosedObject(method, raw, &r); err != nil {
		return r, err
	}
	invalid := func() (SteeringRequest, error) { return r, fmt.Errorf("invalid %s params", method) }
	if strings.TrimSpace(r.SessionKey) == "" {
		return invalid()
	}
	for _, v := range []*string{r.AgentID, r.SessionID, r.RunID, r.IdempotencyKey, r.InputID} {
		if v != nil && strings.TrimSpace(*v) == "" {
			return invalid()
		}
	}
	if r.InputIDs != nil {
		if len(r.InputIDs) < 1 || len(r.InputIDs) > 100 {
			return invalid()
		}
		seen := make(map[string]bool, len(r.InputIDs))
		for _, id := range r.InputIDs {
			if strings.TrimSpace(id) == "" || seen[id] {
				return invalid()
			}
			seen[id] = true
		}
	}
	if r.Before != nil && *r.Before < 1 {
		return invalid()
	}
	pending := r.InputID != nil || r.InputIDs != nil || r.Before != nil
	send := r.Message != nil || r.IdempotencyKey != nil
	switch method {
	case MethodSessionsSteerTarget:
		if r.SessionID != nil || r.RunID != nil || r.RetryQueued != nil || pending || send {
			return invalid()
		}
	case MethodSessionsSteerActive:
		if r.SessionID == nil || r.RunID == nil || r.RetryQueued != nil || pending || r.Message == nil || *r.Message == "" || r.IdempotencyKey == nil {
			return invalid()
		}
	case MethodChatSteerNow:
		if r.SessionID == nil || r.RunID == nil || len(utf16.Encode([]rune(*r.RunID))) > MaxChatInputRunID || (r.RetryQueued != nil && !*r.RetryQueued) || pending || send {
			return invalid()
		}
	case MethodChatPendingInputsOwn:
		if r.SessionID != nil || r.RunID != nil || r.RetryQueued != nil || send {
			return invalid()
		}
	case MethodChatPendingInputsDismiss:
		if r.SessionID == nil || r.InputIDs == nil || r.InputID != nil || r.Before != nil || r.RunID != nil || r.RetryQueued != nil || send {
			return invalid()
		}
	}
	return r, nil
}
