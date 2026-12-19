package methods

import (
	"encoding/json"
	"fmt"
	"strings"
)

type MemoryLifecycleRequest struct {
	AgentID    string `json:"agentId"`
	SessionKey string `json:"sessionKey"`
	SessionID  string `json:"sessionId"`
}

func DecodeMemoryForget(raw json.RawMessage) (MemoryLifecycleRequest, error) {
	var req MemoryLifecycleRequest
	if err := decodeClosedObject(MethodMemoryForget, raw, &req); err != nil {
		return req, err
	}
	return req, req.validate()
}

type MemoryIntentRequest struct {
	MemoryLifecycleRequest
	ID              string `json:"id"`
	Trigger         string `json:"trigger,omitempty"`
	Reminder        string `json:"reminder,omitempty"`
	TTLSeconds      int64  `json:"ttlSeconds,omitempty"`
	CooldownSeconds int64  `json:"cooldownSeconds,omitempty"`
	MaxFires        int    `json:"maxFires,omitempty"`
}

func DecodeMemoryIntent(method string, raw json.RawMessage) (MemoryIntentRequest, error) {
	var req MemoryIntentRequest
	if err := decodeClosedObject(method, raw, &req); err != nil {
		return req, err
	}
	if err := req.validate(); err != nil {
		return req, err
	}
	if !validMemoryLifecycleID(req.ID) {
		return req, fmt.Errorf("invalid standing intent ID")
	}
	if method == MethodMemoryIntentCancel {
		if req.Trigger != "" || req.Reminder != "" || req.TTLSeconds != 0 || req.CooldownSeconds != 0 || req.MaxFires != 0 {
			return req, fmt.Errorf("cancel does not accept arm parameters")
		}
	} else if req.TTLSeconds < 0 || req.TTLSeconds > 90*86400 || req.CooldownSeconds < 0 || req.CooldownSeconds > 90*86400 || req.MaxFires < 0 || req.MaxFires > 100 {
		return req, fmt.Errorf("invalid standing intent limits")
	}
	return req, nil
}

func (r MemoryLifecycleRequest) validate() error {
	if !validMemoryLifecycleID(r.AgentID) || !validMemoryLifecycleID(r.SessionKey) || !validMemoryLifecycleID(r.SessionID) {
		return fmt.Errorf("agentId, sessionKey and sessionId are required")
	}
	return nil
}

func validMemoryLifecycleID(s string) bool {
	return s != "" && len(s) <= 256 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\r\n\x00")
}
