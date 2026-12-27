package methods

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"
)

const (
	MethodMemorySyncStatus = "memory.sync.status"
	MethodMemorySyncRetry  = "memory.sync.retry"
)

type MemorySyncRelayStatus struct {
	URL           string `json:"url"`
	Connected     bool   `json:"connected"`
	Authenticated bool   `json:"authenticated"`
	Negentropy    bool   `json:"negentropy"`
	Degraded      bool   `json:"degraded"`
	Incomplete    bool   `json:"incomplete"`
	Reason        string `json:"reason,omitempty"`
}

type MemorySyncStatus struct {
	Enabled          bool                    `json:"enabled"`
	KeyHolder        string                  `json:"keyHolder"`
	SignerReachable  *bool                   `json:"signerReachable,omitempty"`
	SignerLastReply  *time.Time              `json:"signerLastReply,omitempty"`
	SignerNextResend *time.Time              `json:"signerNextResend,omitempty"`
	Unverified       int                     `json:"unverified,omitempty"`
	Signer           int                     `json:"signer,omitempty"`
	CanDerive        bool                    `json:"canDerive"`
	Agent            string                  `json:"agent"`
	Owner            string                  `json:"owner"`
	Relays           []MemorySyncRelayStatus `json:"relays"`
	Held             int                     `json:"held"`
	Staged           int                     `json:"staged"`
	Sealed           int                     `json:"sealed"`
	Unpublished      int                     `json:"unpublished"`
	Incomplete       bool                    `json:"incomplete"`
	Reason           string                  `json:"reason,omitempty"`
}

type MemorySyncRetryRequest struct {
	Relay string `json:"relay,omitempty"`
}

func DecodeMemorySyncParams(method string, raw json.RawMessage) (MemorySyncRetryRequest, error) {
	invalid := errors.New("invalid memory sync params")
	var req MemorySyncRetryRequest
	if len(raw) == 0 {
		return req, nil
	}
	if method != MethodMemorySyncStatus && method != MethodMemorySyncRetry {
		return req, invalid
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return req, invalid
	}
	for k, v := range fields {
		if k != "relay" || method != MethodMemorySyncRetry || bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, &req.Relay) != nil || req.Relay == "" {
			return req, invalid
		}
	}
	return req, nil
}
