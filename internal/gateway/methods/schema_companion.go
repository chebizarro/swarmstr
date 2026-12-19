package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	MethodSessionsCompanionAsk   = "sessions.companion.ask"
	MethodSessionsCompanionState = "sessions.companion.state"
	MethodSessionsCompanionReset = "sessions.companion.reset"
)

type CompanionRequest struct {
	SessionKey       string            `json:"sessionKey"`
	AgentID          *string           `json:"agentId"`
	Question         *string           `json:"question"`
	AskID            *string           `json:"askId"`
	CancelAskID      *string           `json:"cancelAskId"`
	SelectionContext *string           `json:"selectionContext"`
	Attachments      []json.RawMessage `json:"attachments"`
	Model            *string           `json:"model"`
	ThinkingLevel    *string           `json:"thinkingLevel"`
	FastMode         json.RawMessage   `json:"fastMode"`
}

func DecodeCompanion(method string, raw json.RawMessage) (CompanionRequest, error) {
	var r CompanionRequest
	if err := decodeClosedObject(method, raw, &r); err != nil {
		return r, err
	}
	invalid := fmt.Errorf("invalid %s params", method)
	if strings.TrimSpace(r.SessionKey) == "" {
		return r, invalid
	}
	for _, s := range []*string{r.AgentID, r.AskID, r.CancelAskID, r.Model, r.ThinkingLevel, r.SelectionContext} {
		if s != nil && strings.TrimSpace(*s) == "" {
			return r, invalid
		}
	}
	if r.SelectionContext != nil && utf8.RuneCountInString(*r.SelectionContext) > 16000 {
		return r, invalid
	}
	if r.FastMode != nil && !bytes.Equal(r.FastMode, []byte("true")) && !bytes.Equal(r.FastMode, []byte("false")) &&
		!bytes.Equal(r.FastMode, []byte(`"auto"`)) && !bytes.Equal(r.FastMode, []byte(`"ultrafast"`)) {
		return r, invalid
	}
	if method == MethodSessionsCompanionAsk {
		if r.Question == nil || strings.TrimSpace(*r.Question) == "" || utf8.RuneCountInString(*r.Question) > 400 || r.CancelAskID != nil {
			return r, invalid
		}
	} else if r.Question != nil || r.AskID != nil || r.SelectionContext != nil || r.Attachments != nil || r.Model != nil ||
		r.ThinkingLevel != nil || r.FastMode != nil || (r.CancelAskID != nil && method != MethodSessionsCompanionReset) {
		return r, invalid
	}
	return r, nil
}
