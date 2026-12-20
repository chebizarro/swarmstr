package methods

import (
	"encoding/json"
	"fmt"
	"strings"

	"metiq/internal/gateway/protocol"
)

const MethodSessionsMove = "sessions.move"

type SessionsMoveRequest struct {
	Key      string
	AgentID  string
	Expected struct {
		Generation    uint64 `json:"generation"`
		EnvironmentID string `json:"environmentId"`
		OwnerEpoch    uint64 `json:"ownerEpoch"`
	}
	Target struct {
		Kind         string  `json:"kind"`
		ProfileID    *string `json:"profileId"`
		DeviceID     *string `json:"deviceId"`
		MachineClass *string `json:"machineClass"`
		OS           *string `json:"os"`
	}
	AbandonSource bool
}

func DecodeSessionsMoveParams(raw json.RawMessage) (SessionsMoveRequest, error) {
	var req SessionsMoveRequest
	var w struct {
		Key           string          `json:"key"`
		AgentID       *string         `json:"agentId"`
		Expected      json.RawMessage `json:"expected"`
		Target        json.RawMessage `json:"target"`
		AbandonSource *bool           `json:"abandonSource"`
	}
	invalid := fmt.Errorf("invalid sessions.move params")
	if err := decodeClosedObject(MethodSessionsMove, raw, &w); err != nil {
		return req, err
	}
	if strings.TrimSpace(w.Key) == "" || (w.AgentID != nil && strings.TrimSpace(*w.AgentID) == "") {
		return req, invalid
	}
	var expected struct {
		Generation    *uint64 `json:"generation"`
		EnvironmentID string  `json:"environmentId"`
		OwnerEpoch    uint64  `json:"ownerEpoch"`
	}
	if err := decodeClosedObject(MethodSessionsMove, w.Expected, &expected); err != nil {
		return req, err
	}
	if expected.Generation == nil || *expected.Generation > 9007199254740991 || expected.OwnerEpoch == 0 ||
		expected.OwnerEpoch > 9007199254740991 || strings.TrimSpace(expected.EnvironmentID) == "" {
		return req, invalid
	}
	if err := decodeClosedObject(MethodSessionsMove, w.Target, &req.Target); err != nil {
		return req, err
	}
	t := req.Target
	switch t.Kind {
	case "gateway":
		if t.ProfileID != nil || t.DeviceID != nil || t.MachineClass != nil || t.OS != nil {
			return req, invalid
		}
	case "profile":
		if t.ProfileID == nil || strings.TrimSpace(*t.ProfileID) == "" || t.DeviceID != nil || w.AbandonSource != nil ||
			(t.MachineClass != nil && (len(*t.MachineClass) == 0 || len(*t.MachineClass) > 128)) ||
			(t.OS != nil && (len(*t.OS) == 0 || len(*t.OS) > 64)) {
			return req, invalid
		}
	case "device":
		if t.DeviceID == nil || strings.TrimSpace(*t.DeviceID) == "" || t.ProfileID != nil || t.MachineClass != nil || t.OS != nil || w.AbandonSource != nil {
			return req, invalid
		}
	default:
		return req, invalid
	}
	if w.AbandonSource != nil && !*w.AbandonSource {
		return req, invalid
	}
	req.Key = w.Key
	if w.AgentID != nil {
		req.AgentID = *w.AgentID
	}
	req.Expected.Generation, req.Expected.OwnerEpoch, req.Expected.EnvironmentID = *expected.Generation, expected.OwnerEpoch, expected.EnvironmentID
	req.AbandonSource = w.AbandonSource != nil
	return req, nil
}

func SessionsMoveScope(raw json.RawMessage) string {
	if req, err := DecodeSessionsMoveParams(raw); err == nil && req.Target.Kind == "profile" {
		return protocol.MethodScopeOperatorAdmin
	}
	return protocol.MethodScopeOperatorWrite
}
