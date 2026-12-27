package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/store/state"
)

func TestFleetTasksConfigLoadAndValidate(t *testing.T) {
	pubkey := strings.Repeat("a", 64)
	path := filepath.Join(t.TempDir(), "config.json")
	raw := `{
		"fleet_tasks":{
			"enabled":true,
			"trusted_pubkeys":["` + pubkey + `"],
			"trusted_collection_pubkeys":["` + pubkey + `"],
			"collection_sources":[{"author":"` + pubkey + `","type":"queue","id":"fleet"}],
			"relays":["wss://relay.example"],
			"max_future_skew_seconds":120,
			"claim_settlement_seconds":10,
			"arbiter_pubkey":"` + pubkey + `",
			"intake":{"enabled":true,"claim_unassigned":false,"max_concurrent":2}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadConfigFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if !doc.FleetTasks.Enabled || len(doc.FleetTasks.TrustedPubKeys) != 1 ||
		len(doc.FleetTasks.CollectionSources) != 1 ||
		doc.FleetTasks.MaxFutureSkewSeconds != 120 ||
		doc.FleetTasks.ClaimSettlementSeconds != 10 ||
		doc.FleetTasks.ArbiterPubkey != pubkey || !doc.FleetTasks.Intake.Enabled ||
		doc.FleetTasks.Intake.MaxConcurrent != 2 || doc.FleetTasks.Intake.ClaimUnassigned == nil || *doc.FleetTasks.Intake.ClaimUnassigned {
		t.Fatalf("unexpected fleet config: %#v", doc.FleetTasks)
	}
	if errs := ValidateConfigDoc(doc); len(errs) != 0 {
		t.Fatalf("ValidateConfigDoc: %v", errs)
	}
}

func TestFleetTasksConfigFailsClosed(t *testing.T) {
	errs := ValidateConfigDoc(state.ConfigDoc{FleetTasks: state.FleetTasksConfig{
		Enabled:                  true,
		TrustedPubKeys:           []string{"not-a-pubkey"},
		TrustedCollectionPubKeys: []string{strings.Repeat("b", 64), strings.Repeat("b", 64)},
		Relays:                   []string{"https://not-a-relay"},
		MaxFutureSkewSeconds:     -1,
		ClaimSettlementSeconds:   -1,
		CollectionSources: []state.FleetTaskCollectionSource{{
			Author: strings.Repeat("c", 64), Type: "other",
		}},
	}})
	if len(errs) < 7 {
		t.Fatalf("expected fleet validation failures, got %v", errs)
	}
}

func TestFleetBoardConfig(t *testing.T) {
	pk := strings.Repeat("a", 64)
	file := filepath.Join(t.TempDir(), "config.json")
	raw := `{"fleet_tasks":{"enabled":true,"board":{"relay":"wss://board.example","relay_pubkey":"` + pk + `","issuers":["` + pk + `"]},"intake":{"enabled":true,"roles":["ops"],"skills_dir":"/example/skills"}}}`
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadConfigFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if errs := ValidateConfigDoc(doc); len(errs) != 0 {
		t.Fatal(errs)
	}
	cfg := doc.FleetTasks
	if cfg.Board == nil || cfg.Board.RelayPubkey != pk || len(cfg.Board.Issuers) != 1 || len(cfg.Intake.Roles) != 1 || cfg.Intake.Roles[0] != "ops" || cfg.Intake.SkillsDir != "/example/skills" {
		t.Fatalf("board config not loaded: %+v", cfg)
	}
	cfg.ArbiterPubkey = pk
	cfg.TrustedPubKeys = []string{pk}
	if errs := validateFleetTasks(cfg); len(errs) != 1 || !strings.Contains(errs[0].Error(), "mutually exclusive") {
		t.Fatalf("mixed modes not rejected: %v", errs)
	}
	cfg.ArbiterPubkey = ""
	cfg.Intake.Roles = []string{"not-a-role"}
	cfg.Board.Issuers = nil
	if errs := validateFleetTasks(cfg); len(errs) != 2 {
		t.Fatalf("bad roles and missing issuer not rejected: %v", errs)
	}
}
