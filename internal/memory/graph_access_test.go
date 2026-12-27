package memory

import (
	"context"
	"errors"
	"fmt"
	"metiq/internal/store/state"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"metiq/internal/config"
)

func TestMemoryAccessTeamMembership(t *testing.T) {
	cfg, err := config.ParseConfigBytes([]byte(fmt.Sprintf(`{"agents":[{"id":"Build"},{"id":"Other"}],"memory":{"teams":[{"team_id":"Ops","agents":["Build"],"operators":[%q]}]}}`, testResidentPubKey)), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	teams, err := config.MemoryTeamsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	key, err := TeamPartitionKey(teams, "Ops", "Build", "")
	if err != nil {
		t.Fatal(err)
	}
	r := MemoryRecord{ID: "note", AgentID: "Build", Scope: MemoryRecordScopeTeam, PartitionKey: key, ValidFrom: time.Now().Add(-time.Hour)}
	for _, tt := range []struct {
		name, agent, operator string
		admin, want           bool
	}{
		{name: "member agent", agent: "Build", want: true},
		{name: "nonmember agent", agent: "Other"},
		{name: "member operator", agent: "Build", operator: testResidentPubKey, want: true},
		{name: "membership does not override selected agent", agent: "Other", operator: testResidentPubKey},
		{name: "admin without membership", agent: "Build", admin: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			access := NewMemoryAccess(AccessBinding{PartitionBinding: PartitionBinding{AgentID: tt.agent}, Agents: []string{"Build", "Other"}, Teams: teams, Operator: tt.operator != "" || tt.admin, Admin: tt.admin, TeamOperatorPubKey: tt.operator})
			if got := access.Allows(t.Context(), r); got != tt.want {
				t.Fatalf("admission=%v want %v", got, tt.want)
			}
		})
	}
}

func TestMemoryAccessHydratesAndRechecksHead(t *testing.T) {
	db := newUnifiedTestSQLiteBackend(t)
	binding := PartitionBinding{AgentID: "Build", SessionID: "session"}
	key, _ := binding.Key(MemoryRecordScopeLocal)
	actor := GraphActor{ID: "agent:Build", AgentID: "Build", PartitionKey: key}
	write := WithMemoryWriteActor(t.Context(), actor)
	rec := MemoryRecord{ID: "first", Text: "actual body", AgentID: "forged", OriginClass: MemoryOriginAgent}
	if err := db.WriteMemoryRecord(write, rec); err != nil {
		t.Fatal(err)
	}
	access := NewMemoryAccess(AccessBinding{PartitionBinding: binding, Agents: []string{"Build"}})
	r, ok, err := ReadAdmittedMemory(t.Context(), db, access, rec.ID)
	if err != nil || !ok || r.AgentID != "Build" {
		t.Fatalf("exact attribution: %v %v %v", r.AgentID, ok, err)
	}
	hits, err := AdmitMemoryHits(t.Context(), db, access.ForPrompt(), []IndexedMemory{{MemoryID: rec.ID, Text: "forged projection"}})
	if err != nil || len(hits) != 1 || hits[0].Text != rec.Text {
		t.Fatalf("projection hydration: %+v %v", hits, err)
	}
	var callbackErr error
	checks := 0
	mutated := false
	gate := NewMemoryAccess(AccessBinding{PartitionBinding: binding, Agents: []string{"Build"}, SessionAllows: func(_ context.Context, _ string) bool {
		checks++
		if checks == 2 {
			mutated = true
			_, callbackErr = db.UpdateMemoryRecord(write, rec.ID, map[string]any{"text": "new head"})
		}
		return true
	}})
	if _, ok, err := ReadAdmittedMemory(t.Context(), db, gate, rec.ID); err != nil || ok || callbackErr != nil || !mutated {
		t.Fatalf("stale head admitted: %v %v %v %v", ok, err, callbackErr, mutated)
	}
}

func reflectionAccessContract(t *testing.T, f graphContractFixture) {
	store := graphContractStore(t, f)
	part := PartitionBinding{OwnerPubKey: testResidentPubKey, AgentID: "Build"}
	key, _ := part.Key(MemoryRecordScopeUser)
	for _, r := range []struct{ id, agent, kind, text string }{
		{"visible", "Build", MemoryRecordTypeEpisode, "We decided to require a canary rollout before deploying."},
		{"hidden", "build", MemoryRecordTypeEpisode, "We decided to require review before deploying."},
		{"hidden-target", "build", MemoryRecordTypeDecision, "Different protected target."},
	} {
		ctx := WithMemoryWriteActor(t.Context(), GraphActor{ID: "agent:" + r.agent, AgentID: r.agent, PartitionKey: key})
		if err := f.write(ctx, MemoryRecord{ID: r.id, Scope: MemoryRecordScopeUser, Type: r.kind, Subject: "deploy", Text: r.text, OriginClass: MemoryOriginAgent, Confidence: .8, Salience: .7}); err != nil {
			t.Fatal(err)
		}
	}
	access := NewMemoryAccess(AccessBinding{PartitionBinding: part, Agents: []string{"Build", "build"}})
	ctx := WithMemoryAccess(t.Context(), access)
	got, err := MemoryReflect(ctx, store, MemoryReflectRequest{})
	if err != nil || got.Inspected != 1 || len(got.Candidates) != 1 {
		t.Fatalf("reflection listing: %+v %v", got, err)
	}
	c := got.Candidates[0]
	if !slices.Equal(c.SourceIDs, []string{"visible"}) || len(c.TargetIDs) != 0 {
		t.Fatalf("hidden evidence in candidate: %+v", c)
	}
	if _, err := MemoryApplyReflection(ctx, store, MemoryApplyReflectionRequest{CandidateID: c.ID, Action: ReflectionActionMerge, TargetIDs: []string{"hidden-target"}}); !errors.Is(err, ErrGraphNotFound) {
		t.Fatalf("hidden override: %v", err)
	}
	applied, err := MemoryApplyReflection(ctx, store, MemoryApplyReflectionRequest{CandidateID: c.ID, Action: ReflectionActionPromote})
	if err != nil || !applied.Applied || applied.Record == nil || applied.Record.AgentID != "Build" {
		t.Fatalf("visible evidence apply: %+v %v", applied, err)
	}
}

func TestMemoryAccessFileCandidateCannotChangeAfterSelection(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "note.md")
	selected := []byte("---\nname: old\n---\nold body")
	if err := os.WriteFile(path, selected, 0600); err != nil {
		t.Fatal(err)
	}
	hash := fileMemoryContentChecksum(selected)
	if !AdmitsFileProjection(ctx, nil, MemoryAccess{}, path, hash) {
		t.Fatal("unchanged native note rejected")
	}
	if err := os.WriteFile(path, []byte("---\nname: replacement\n---\nnew body"), 0600); err != nil {
		t.Fatal(err)
	}
	if AdmitsFileProjection(ctx, nil, MemoryAccess{}, path, hash) {
		t.Fatal("different bytes admitted for selected candidate")
	}
}

func TestMemoryAccessLegacyForgetChecksExactSession(t *testing.T) {
	ctx := t.Context()
	idx, err := OpenIndex(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	idx.Add(state.MemoryDoc{MemoryID: "own", SessionID: "own-session", Text: "own note"})
	idx.Add(state.MemoryDoc{MemoryID: "other", SessionID: "other-session", Text: "other note"})
	access := NewMemoryAccess(AccessBinding{PartitionBinding: PartitionBinding{AgentID: "main", SessionID: "own-session"}, Agents: []string{"main"}, AllowLegacy: true})
	if _, _, err := AdmitAgentForget(ctx, idx, access, "other"); !errors.Is(err, ErrGraphNotFound) {
		t.Fatalf("cross-session forget: %v", err)
	}
	admitted, _, err := AdmitAgentForget(ctx, idx, access, "own")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := ForgetMemoryRecord(admitted, idx, "own", "soft_delete"); err != nil || !ok {
		t.Fatalf("own session forget: %v %v", ok, err)
	}
	if _, found, err := idx.GetMemoryRecord(ctx, "other"); err != nil || !found {
		t.Fatalf("other session record changed: %v %v", found, err)
	}
}
