package memory

import (
	"context"
	"slices"
	"strings"
	"testing"

	"metiq/internal/config"
)

const testResidentPubKey = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

func TestPartitionKeyEncoding(t *testing.T) {
	binding := PartitionBinding{OwnerPubKey: strings.ToUpper(testResidentPubKey), AgentID: " Build:Agent ", WorkspaceID: ` Space/"Docs" `, SessionID: " Session:One "}
	for _, tt := range []struct{ scope, want string }{
		{MemoryRecordScopeUser, `mg1:["user","` + testResidentPubKey + `"]`},
		{MemoryRecordScopeAgent, `mg1:["agent","` + testResidentPubKey + `","Build:Agent"]`},
		{MemoryRecordScopeProject, `mg1:["project","` + testResidentPubKey + `","Space/\"Docs\""]`},
		{MemoryRecordScopeLocal, `mg1:["local","Session:One"]`},
		{MemoryRecordScopeSession, `mg1:["session","Session:One"]`},
	} {
		t.Run(tt.scope, func(t *testing.T) {
			got, err := binding.Key(tt.scope)
			if err != nil || got != tt.want {
				t.Fatalf("key = %q, %v; want %q", got, err, tt.want)
			}
			got, err = (PartitionBinding{}).Key(tt.scope)
			if got != "" || err == nil {
				t.Fatalf("missing binding resolved: %q, %v", got, err)
			}
		})
	}
	for _, tt := range []struct {
		scope   string
		binding PartitionBinding
	}{
		{MemoryRecordScopeAgent, PartitionBinding{OwnerPubKey: testResidentPubKey}},
		{MemoryRecordScopeProject, PartitionBinding{OwnerPubKey: testResidentPubKey}},
		{MemoryRecordScopeSession, PartitionBinding{SessionID: "\xff"}},
		{MemoryRecordScopeTeam, binding},
		{"quarantine", binding},
	} {
		if got, err := tt.binding.Key(tt.scope); got != "" || err == nil {
			t.Fatalf("unexpected partition %q for %q (%v)", got, tt.scope, err)
		}
	}
}

func TestTeamPartitionKeyMembership(t *testing.T) {
	doc, err := config.ParseConfigBytes([]byte(`{"agents":[{"id":"Build"}],"memory":{"teams":[{"team_id":" Ops ","agents":[" Build "],"operators":["`+testResidentPubKey+`"]},{"team_id":"Other"}]}}`), "config.json")
	if err != nil {
		t.Fatal(err)
	}
	teams, err := config.MemoryTeamsFromConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ team, agent, operator, want string }{
		{" Ops ", "Build", "", `mg1:["team","Ops"]`},
		{"Ops", "", strings.ToUpper(testResidentPubKey), `mg1:["team","Ops"]`},
		{"Ops", "build", "", ""},
		{"ops", "Build", "", ""},
		{"Other", "Build", "", ""},
		{"Ops", "", "", ""},
		{"Ops", "", "c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5", ""},
		{"Ops", "Build", "unlisted", ""},
		{"Ops", testResidentPubKey, "", ""},
	} {
		got, err := TeamPartitionKey(teams, tt.team, tt.agent, tt.operator)
		if got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("team=%q agent=%q operator=%q: got %q, %v; want %q", tt.team, tt.agent, tt.operator, got, err, tt.want)
		}
	}
	if got, err := TeamPartitionKey(config.MemoryTeams{}, "Ops", "Build", ""); got != "" || err == nil {
		t.Fatalf("absent teams granted membership: %q, %v", got, err)
	}
}

func TestRecordIDsRemainOpaqueInSQLite(t *testing.T) {
	backend := newUnifiedTestSQLiteBackend(t)
	ctx := context.Background()
	rec := MemoryRecord{ID: " Version:A ", Text: "test opaque identifiers", Supersedes: []string{" Old:A,B ", "old:a,b", "Old:A,B", " "}, SupersededBy: " Next:A "}
	normalized, err := NormalizeMemoryRecord(MemoryRecord{Text: rec.Text, LineageID: " Lineage:A "})
	if err != nil || normalized.LineageID != "Lineage:A" {
		t.Fatalf("lineage ID lost: %q, %v", normalized.LineageID, err)
	}
	ctx = sqliteFixtureContext(t, MemoryRecordScopeLocal, "")
	for _, id := range []string{"Old:A,B", "old:a,b"} {
		if err := backend.WriteMemoryRecord(ctx, MemoryRecord{ID: id, Text: "old"}); err != nil {
			t.Fatal(err)
		}
	}
	rec.SupersededBy = ""
	if err := backend.WriteMemoryRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := backend.WriteMemoryRecord(ctx, MemoryRecord{ID: "Next:A", Text: "next", Supersedes: []string{"Version:A"}}); err != nil {
		t.Fatal(err)
	}
	got, found, err := backend.GetMemoryRecord(ctx, "Version:A")
	if err != nil || !found || got.ID != "Version:A" || got.SupersededBy != "Next:A" || !slices.Equal(got.Supersedes, []string{"Old:A,B", "old:a,b"}) {
		t.Fatalf("opaque IDs changed: %+v, found=%t, err=%v", got, found, err)
	}
}
