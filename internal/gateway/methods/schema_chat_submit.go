package methods

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

type ChatSubmitRequest struct {
	SessionKey      string `json:"sessionKey"`
	ClientMessageID string `json:"clientMessageId"`
	Text            string `json:"text"`
	AgentID         string `json:"agentId,omitempty"`
}

type ChatSubmitStatusRequest struct {
	ClientMessageID string `json:"clientMessageId"`
}

type ChatSubmitReceipt struct {
	ClientMessageID string `json:"clientMessageId"`
	SessionKey      string `json:"sessionKey,omitempty"`
	State           string `json:"state"`
	RunID           string `json:"runId,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

func validateClientMessageID(id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return fmt.Errorf("invalid clientMessageId: expected a lowercase UUID")
	}
	return nil
}

func DecodeChatSubmitParams(raw json.RawMessage) (ChatSubmitRequest, error) {
	var req ChatSubmitRequest
	if err := decodeClosedObject(MethodChatSubmit, raw, &req); err != nil {
		return req, err
	}
	if err := validateClientMessageID(req.ClientMessageID); err != nil {
		return req, err
	}
	req.SessionKey = strings.TrimSpace(req.SessionKey)
	req.Text = strings.TrimSpace(req.Text)
	req.AgentID = strings.ToLower(strings.TrimSpace(req.AgentID))
	if req.SessionKey == "" || req.Text == "" || len(req.Text) > 16*1024 || len(req.AgentID) > 64 {
		return req, fmt.Errorf("invalid chat.submit: sessionKey and text are required; text is limited to 16 KiB and agentId to 64 bytes")
	}
	return req, nil
}

func DecodeChatSubmitStatusParams(raw json.RawMessage) (ChatSubmitStatusRequest, error) {
	var req ChatSubmitStatusRequest
	if err := decodeClosedObject(MethodChatSubmitStatus, raw, &req); err != nil {
		return req, err
	}
	return req, validateClientMessageID(req.ClientMessageID)
}
