package methods

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	MethodSessionReactionsList = "session.reactions.list"
	MethodSessionReactionsSet  = "session.reactions.set"
)

type SessionReactionsRequest struct {
	SessionKey string  `json:"sessionKey"`
	AgentID    *string `json:"agentId"`
	MessageID  *string `json:"messageId"`
	Emoji      *string `json:"emoji"`
	Remove     *bool   `json:"remove"`
}

func DecodeSessionReactionsParams(method string, raw json.RawMessage) (SessionReactionsRequest, error) {
	var req SessionReactionsRequest
	if err := decodeClosedObject(method, raw, &req); err != nil {
		return req, err
	}
	invalid := fmt.Errorf("invalid %s params", method)
	if strings.TrimSpace(req.SessionKey) == "" || (req.AgentID != nil && strings.TrimSpace(*req.AgentID) == "") {
		return req, invalid
	}
	if method == MethodSessionReactionsList {
		if req.MessageID != nil || req.Emoji != nil || req.Remove != nil {
			return req, invalid
		}
	} else if req.MessageID == nil || strings.TrimSpace(*req.MessageID) == "" || req.Emoji == nil || !isReactionEmoji(*req.Emoji) {
		return req, invalid
	}
	return req, nil
}

var reactionEmojiPattern = regexp.MustCompile(reactionEmojiExpression)

func isReactionEmoji(s string) bool {
	return utf8.RuneCountInString(s) <= 32 && reactionEmojiPattern.MatchString(s)
}
