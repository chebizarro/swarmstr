package methods

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

type MemoryEnrichmentRetryRequest struct {
	VersionID string  `json:"versionId"`
	AgentID   *string `json:"agentId,omitempty"`
}

type MemoryEnrichmentRetryResult struct {
	Requeued bool `json:"requeued"`
}

func DecodeMemoryEnrichmentRetryParams(raw json.RawMessage) (MemoryEnrichmentRetryRequest, error) {
	var r MemoryEnrichmentRetryRequest
	if err := decodeMemoryEditorParams(MethodMemoryEnrichmentRetry, raw, &r, "versionId", "agentId"); err != nil {
		return r, err
	}
	if strings.ContainsAny(r.VersionID, "\n\r  ") || r.VersionID == "" || strings.TrimSpace(r.VersionID) != r.VersionID || utf8.RuneCountInString(r.VersionID) > 256 ||
		(r.AgentID != nil && (strings.ContainsAny(*r.AgentID, "\n\r  ") || *r.AgentID == "" || strings.TrimSpace(*r.AgentID) != *r.AgentID || utf8.RuneCountInString(*r.AgentID) > 256)) {
		return r, fmt.Errorf("%s: invalid versionId or agentId", MethodMemoryEnrichmentRetry)
	}
	return r, nil
}
