package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"metiq/internal/gateway/protocol"
)

const MethodSessionsPatchMany = "sessions.patchMany"

type SessionPatchTarget struct {
	Key                       string          `json:"key"`
	AgentID                   string          `json:"agentId,omitempty"`
	ExpectedSessionID         string          `json:"expectedSessionId,omitempty"`
	ExpectedLifecycleRevision json.RawMessage `json:"expectedLifecycleRevision,omitempty"`
}

type SessionsPatchManyRequest struct {
	Targets []SessionPatchTarget `json:"targets"`
	Patch   map[string]any       `json:"patch"`
}

// The batch surface supports presentation metadata, not changes whose effects
// live outside SessionDoc (for example sandbox mode or archive undo).
func DecodeSessionsPatchMany(raw json.RawMessage) (SessionsPatchManyRequest, error) {
	var wire struct {
		Targets []json.RawMessage `json:"targets"`
		Patch   map[string]any    `json:"patch"`
	}
	var req SessionsPatchManyRequest
	if err := decodeClosedObject(MethodSessionsPatchMany, raw, &wire); err != nil {
		return req, err
	}
	if len(wire.Targets) < 1 || len(wire.Targets) > 100 || len(wire.Patch) == 0 {
		return req, fmt.Errorf("%s invalid params: requires 1–100 targets and a nonempty patch", MethodSessionsPatchMany)
	}
	seen := map[string]bool{}
	for _, item := range wire.Targets {
		var target SessionPatchTarget
		decoder := json.NewDecoder(bytes.NewReader(item))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&target); err != nil {
			return req, fmt.Errorf("invalid %s target: %w", MethodSessionsPatchMany, err)
		}
		target.Key = strings.TrimSpace(target.Key)
		if target.Key == "" || seen[target.Key] {
			return req, fmt.Errorf("invalid or duplicate session key %q", target.Key)
		}
		seen[target.Key] = true
		if revision := target.ExpectedLifecycleRevision; len(revision) != 0 && !bytes.Equal(revision, []byte("null")) {
			var s string
			if json.Unmarshal(revision, &s) != nil || strings.TrimSpace(s) == "" {
				return req, fmt.Errorf("invalid expectedLifecycleRevision for %q", target.Key)
			}
		}
		req.Targets = append(req.Targets, target)
	}
	req.Patch = wire.Patch
	for name, value := range req.Patch {
		switch name {
		case "label", "autoLabel", "icon", "color", "category":
			if _, ok := value.(string); value == nil || ok {
				continue
			}
		case "boardFace":
			if value == "chat" || value == "dashboard" {
				continue
			}
		case "boardPresentation":
			if value == nil || value == "split" || value == "expanded" {
				continue
			}
		case "pinned", "sidebarRoot":
			if _, ok := value.(bool); ok {
				continue
			}
		default:
			return req, fmt.Errorf("unsupported sessions.patchMany field %q", name)
		}
		return req, fmt.Errorf("invalid sessions.patchMany value for %q", name)
	}
	return req, nil
}

// Match the pinned dynamic policy, including for fields that the decoder
// subsequently rejects. Unrecognized fields must never reduce the scope.
func SessionsPatchManyScope(raw json.RawMessage) string {
	var w struct {
		Patch map[string]json.RawMessage `json:"patch"`
	}
	if json.Unmarshal(raw, &w) != nil {
		return protocol.MethodScopeOperatorWrite
	}
	for field, value := range w.Patch {
		switch field {
		case "label", "autoLabel", "icon", "color", "category", "boardFace", "boardPresentation", "pinned", "sidebarRoot", "sidebarParentKey", "archived", "requestArchiveUndo", "snoozedUntil", "unread", "model", "agentRuntime", "thinkingLevel", "cyberAccessProgram", "fastMode", "communication":
		case "permissionMode":
			var mode string
			if json.Unmarshal(value, &mode) != nil || mode == "full" {
				return protocol.MethodScopeOperatorAdmin
			}
		default:
			return protocol.MethodScopeOperatorAdmin
		}
	}
	return protocol.MethodScopeOperatorWrite
}
