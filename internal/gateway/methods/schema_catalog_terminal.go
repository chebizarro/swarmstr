package methods

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"
)

const MethodSessionsCatalogStartTerminal = "sessions.catalog.startTerminal"

type CatalogStartTerminalRequest struct {
	CatalogID      string  `json:"catalogId"`
	HostID         *string `json:"hostId"`
	AgentID        string  `json:"agentId"`
	Cwd            string  `json:"cwd"`
	InitialMessage *string `json:"initialMessage"`
}

func DecodeCatalogStartTerminal(raw json.RawMessage) (CatalogStartTerminalRequest, error) {
	var req CatalogStartTerminalRequest
	if err := decodeClosedObject(MethodSessionsCatalogStartTerminal, raw, &req); err != nil {
		return req, err
	}
	if strings.TrimSpace(req.AgentID) == "" || strings.TrimSpace(req.CatalogID) == "" ||
		(req.HostID != nil && strings.TrimSpace(*req.HostID) == "") ||
		len(req.Cwd) == 0 || len(utf16.Encode([]rune(req.Cwd))) > 4096 ||
		(req.InitialMessage != nil && (strings.ContainsRune(*req.InitialMessage, 0) || len(utf16.Encode([]rune(*req.InitialMessage))) > 16384)) {
		return req, fmt.Errorf("invalid sessions.catalog.startTerminal params")
	}
	return req, nil
}
