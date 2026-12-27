package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"metiq/internal/nostr/nostrhex"
	"metiq/internal/store/state"
)

// MemoryTeams is a validated membership snapshot. Its zero value denies all
// callers. Agents and operators occupy separate namespaces.
type MemoryTeams struct {
	byID map[string]memoryTeam
}

type memoryTeam struct {
	ID        string   `json:"team_id"`
	Agents    []string `json:"agents"`
	Operators []string `json:"operators"`
}

// MemoryTeamsFromConfig resolves Extra["memory"]["teams"]. Invalid input
// never produces a partially usable snapshot.
func MemoryTeamsFromConfig(doc state.ConfigDoc) (MemoryTeams, error) {
	memory, _ := doc.Extra["memory"].(map[string]any)
	raw, exists := memory["teams"]
	if !exists {
		return MemoryTeams{}, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return MemoryTeams{}, fmt.Errorf("memory.teams: %w", err)
	}
	var teams []memoryTeam
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&teams); err != nil {
		return MemoryTeams{}, fmt.Errorf("memory.teams: %w", err)
	}
	if teams == nil {
		return MemoryTeams{}, fmt.Errorf("memory.teams: expected a list")
	}

	agents := map[string]bool{}
	for _, a := range doc.Agents {
		if id := strings.TrimSpace(a.ID); id != "" {
			agents[id] = true
		}
	}
	if len(agents) == 0 {
		agents["main"] = true
	}
	byID := make(map[string]memoryTeam, len(teams))
	var errs []error
	for i, team := range teams {
		path := fmt.Sprintf("memory.teams[%d]", i)
		team.ID = strings.TrimSpace(team.ID)
		if team.ID == "" {
			errs = append(errs, fmt.Errorf("%s.team_id is required", path))
		} else if _, exists := byID[team.ID]; exists {
			errs = append(errs, fmt.Errorf("%s: duplicate team ID %q", path, team.ID))
		}
		for j, id := range team.Agents {
			id = strings.TrimSpace(id)
			if !agents[id] {
				errs = append(errs, fmt.Errorf("%s.agents[%d]: unknown agent ID %q", path, j, id))
			}
			team.Agents[j] = id
		}
		for j, key := range team.Operators {
			pk, err := nostrhex.PubKey(strings.TrimSpace(key))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s.operators[%d]: malformed operator pubkey", path, j))
				continue
			}
			team.Operators[j] = pk.Hex()
		}
		byID[team.ID] = team
	}
	if err := errors.Join(errs...); err != nil {
		return MemoryTeams{}, err
	}
	return MemoryTeams{byID: byID}, nil
}

// Allows reports membership of exactly one authenticated caller identity.
// A selected agent in an operator request is not the caller's identity.
func (t MemoryTeams) Allows(teamID, callerAgentID, callerOperatorPubKey string) bool {
	team, ok := t.byID[strings.TrimSpace(teamID)]
	agentID, operator := strings.TrimSpace(callerAgentID), strings.TrimSpace(callerOperatorPubKey)
	if !ok || (agentID == "") == (operator == "") {
		return false
	}
	if agentID != "" {
		return slices.Contains(team.Agents, agentID)
	}
	pk, err := nostrhex.PubKey(operator)
	return err == nil && slices.Contains(team.Operators, pk.Hex())
}
