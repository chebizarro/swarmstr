package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/store/state"
)

func TestRoleAgentProfiles(t *testing.T) {
	for _, role := range []string{"worker", "foreman", "ops", "reviewer", "clerk"} {
		t.Run(role, func(t *testing.T) {
			dir := t.TempDir()
			c := RoleAgentConfig{Role: role, Board: state.FleetBoardConfig{
				Relay: "ws://127.0.0.1:51101", RelayPubkey: strings.Repeat("ab", 32), Issuers: []string{strings.Repeat("cd", 32)},
			}, SkillsDir: dir, StateDir: dir, BunkerFile: filepath.Join(dir, "bunker"), Model: "http"}
			if role == "worker" || role == "reviewer" {
				c.Workspace = dir
			}
			data, _ := json.Marshal(c)
			path := filepath.Join(dir, "config.json")
			for _, field := range []string{"", "channels", "persona", "soul", "memory", "dm", "gateway", "tools"} {
				body := string(data)
				if field != "" {
					body = strings.TrimSuffix(body, "}") + `,"` + field + `":false}`
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				got, err := LoadRoleAgent(path, false)
				if field == "" {
					if err != nil || got.Role != role || !got.FleetTasks().Intake.Enabled {
						t.Fatalf("profile: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), field) {
					t.Fatalf("accepted personal/authority field %s: %v", field, err)
				}
			}
		})
	}
}
