package memory

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"metiq/internal/config"
	"metiq/internal/nostr/nostrhex"
)

// QuarantinePartitionKey is reserved for unbound legacy records. No ordinary
// partition resolver produces it. It is not an access grant.
const QuarantinePartitionKey = "mg1:[\"quarantine\"]"

// PartitionBinding contains daemon-resolved identifiers, not values from a
// record, tool parameters, or untrusted source metadata. WorkspaceID must be a
// stable workspace identifier, not a raw path.
type PartitionBinding struct {
	OwnerPubKey string
	AgentID     string
	WorkspaceID string
	SessionID   string
}

// PartitionBinding constructs the graph binding from trusted scope context and
// a resident established by the mutation admission path. The legacy workspace
// path is deliberately not a fallback.
func (s ScopedContext) PartitionBinding(residentPubKey string) PartitionBinding {
	return PartitionBinding{OwnerPubKey: residentPubKey, AgentID: s.AgentID, WorkspaceID: s.WorkspaceID, SessionID: s.SessionID}
}

// Key encodes the non-team scope and its identity components. This format is
// persisted: mg1: followed by a compact Go JSON array of strings, with the
// scope first. Team keys must go through TeamPartitionKey.
func (b PartitionBinding) Key(scope string) (string, error) {
	var owner string
	switch scope {
	case MemoryRecordScopeUser, MemoryRecordScopeAgent, MemoryRecordScopeProject:
		pk, err := nostrhex.PubKey(strings.TrimSpace(b.OwnerPubKey))
		if err != nil {
			return "", fmt.Errorf("memory partition requires a resident pubkey")
		}
		owner = pk.Hex()
	}
	switch scope {
	case MemoryRecordScopeUser:
		return encodePartitionKey(scope, owner)
	case MemoryRecordScopeAgent:
		return encodePartitionKey(scope, owner, b.AgentID)
	case MemoryRecordScopeProject:
		return encodePartitionKey(scope, owner, b.WorkspaceID)
	case MemoryRecordScopeLocal, MemoryRecordScopeSession:
		return encodePartitionKey(scope, b.SessionID)
	default:
		return "", fmt.Errorf("memory partition cannot be resolved for scope %q", scope)
	}
}

// TeamPartitionKey resolves membership before constructing the key. An
// authenticated caller supplies exactly one of its agent ID or operator pubkey.
func TeamPartitionKey(teams config.MemoryTeams, teamID, callerAgentID, callerOperatorPubKey string) (string, error) {
	if !teams.Allows(teamID, callerAgentID, callerOperatorPubKey) {
		return "", fmt.Errorf("forbidden: memory team membership required")
	}
	return encodePartitionKey(MemoryRecordScopeTeam, teamID)
}

func encodePartitionKey(scope string, identifiers ...string) (string, error) {
	parts := make([]string, 1, 1+len(identifiers))
	parts[0] = scope
	for _, value := range identifiers {
		value = strings.TrimSpace(value)
		if value == "" || !utf8.ValidString(value) {
			return "", fmt.Errorf("memory partition for scope %q requires valid non-empty identifiers", scope)
		}
		parts = append(parts, value)
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return "mg1:" + string(encoded), nil
}

// RecordTeamID extracts only the team selector from a stored partition. The
// caller must still resolve the team key through configured membership.
func RecordTeamID(r MemoryRecord) string {
	raw, ok := strings.CutPrefix(r.PartitionKey, "mg1:")
	var parts []string
	if !ok || json.Unmarshal([]byte(raw), &parts) != nil || len(parts) != 2 || parts[0] != MemoryRecordScopeTeam {
		return ""
	}
	return parts[1]
}
