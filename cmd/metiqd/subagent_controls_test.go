package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/sandbox"
	"metiq/internal/store/state"
)

type steeringTestRuntime struct{ runtimeFunc }

func (steeringTestRuntime) SupportsSteering() bool { return true }

func TestSuspendWrapperPreservesSubagentSteeringCapability(t *testing.T) {
	if !(&suspendAdmissionRuntime{base: steeringTestRuntime{}}).SupportsSteering() {
		t.Fatal("steering-capable runtime lost its capability")
	}
	if (&suspendAdmissionRuntime{}).SupportsSteering() {
		t.Fatal("runtime without steering gained a capability")
	}
}

func TestSteeringChecksOwnerAndGeneration(t *testing.T) {
	c, _, _, _ := newTestAgentRunController(t)
	db, err := openDurableSubagentRegistry(filepath.Join(t.TempDir(), "metiq-parity-agent=w2-subagents.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c.subagents = db
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	owner := agent.ContextWithSessionID(ctx, "owner")
	outsider := agent.ContextWithSessionID(ctx, "outsider")
	entered := make(chan agent.Turn, 2)
	workerCtx := make(chan context.Context, 2)
	c.defaultRuntime = steeringTestRuntime{func(ctx context.Context, turn agent.Turn) (agent.TurnResult, error) {
		entered <- turn
		workerCtx <- ctx
		if turn.UserText == "continue" {
			return agent.TurnResult{Text: `{"ok":true}`}, nil
		}
		<-ctx.Done()
		return agent.TurnResult{}, ctx.Err()
	}}
	req := methods.SessionsSpawnRequest{ParentSessionID: "owner", Message: "first", OutputSchema: []byte(`{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}}`)}
	cfg := state.ConfigDoc{}
	out, err := c.applySessionsSpawn(owner, req, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := out["run_id"].(string)
	var initial agent.Turn
	select {
	case initial = <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	liveCtx := <-workerCtx
	for _, action := range []string{"steer", "send_input", "cancel", "wait"} {
		if _, err := db.operate(outsider, subagentOwner{key: "outsider"}, action, run, 1, "foreign"); err == nil {
			t.Fatalf("foreign %s accepted", action)
		}
		if _, err := db.operate(owner, subagentOwner{key: "owner"}, action, run, 2, "stale"); err == nil {
			t.Fatalf("stale %s accepted", action)
		}
	}
	if owned := db.listOwned(subagentOwner{key: "outsider"}); len(owned) != 0 {
		t.Fatalf("foreign records: %+v", owned)
	}
	if _, err := db.operate(owner, subagentOwner{key: "owner"}, "steer", run, 1, "steer now"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.operate(owner, subagentOwner{key: "owner"}, "send_input", run, 1, "follow-up input"); err != nil {
		t.Fatal(err)
	}
	if got := initial.SteeringDrain(liveCtx); len(got) != 2 {
		t.Fatalf("drained input: %+v", got)
	}
	if _, err := db.operate(owner, subagentOwner{key: "owner"}, "cancel", run, 1, ""); err != nil {
		t.Fatal(err)
	}
	if rec, err := db.Wait(ctx, run); err != nil || rec.Status != "error" {
		t.Fatalf("cancelled outcome %+v, %v", rec, err)
	}
	if _, err := c.resumeSubagent(outsider, run, 1, "continue", cfg, nil, nil); err == nil {
		t.Fatal("foreign resume accepted")
	}
	resumed, err := c.resumeSubagent(owner, run, 1, "continue", cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	newRun := resumed["run_id"].(string)
	if resumed["generation"] != 2 || resumed["session_id"] != out["session_id"] || newRun == run {
		t.Fatalf("continuation: %+v", resumed)
	}
	if _, err := c.resumeSubagent(owner, run, 1, "continue", cfg, nil, nil); err == nil {
		t.Fatal("stale resume accepted")
	}
	if rec, err := db.Wait(ctx, newRun); err != nil || rec.Status != "done" || rec.PreviousRunID != run || rec.Result != `{"ok":true}` {
		t.Fatalf("resumed outcome: %+v, %v", rec, err)
	}
	if prior := db.Get(run); prior.Status != "error" {
		t.Fatalf("old terminal run was changed: %+v", prior)
	}
}

func TestSubagentForkAndDefinitionCannotWiden(t *testing.T) {
	c, sessions, _, _ := newTestAgentRunController(t)
	c.transcripts = state.NewTranscriptRepository(newTestStore(), "author").BindSessionStore(sessions)
	ctx := context.Background()
	if _, err := c.transcripts.PutEntry(ctx, state.TranscriptEntryDoc{Version: 1, SessionID: "parent", EntryID: "p1", Role: "user", Text: "parent history", Unix: 1}); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "metiq-parity-agent=w2-subagents")
	if err := os.MkdirAll(filepath.Join(workspace, "agents"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workspace, "agents", "review.md")
	if err := os.WriteFile(path, []byte("---\ntools: [read, exec]\ntimeout_ms: 500\nmax_output_tokens: 64\n---\nReview carefully."), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := state.ConfigDoc{Extra: map[string]any{"workspace_dir": workspace}, Agents: []state.AgentConfig{{ID: "main", EnabledTools: []string{"read"}, MemoryScope: state.AgentMemoryScopeLocal, WorkspaceDir: workspace}}}
	req := methods.SessionsSpawnRequest{ParentSessionID: "parent", AgentID: "main", Definition: "review", Context: "fork", MemoryScope: state.AgentMemoryScopeUser, TimeoutMS: 1000}
	e, err := prepareSubagentExecution(ctx, c, req, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.options.Tools, []string{"read"}) || e.options.MemoryScope != "local" || e.options.TimeoutMS != 500 || e.options.MaxOutputTokens != 64 || len(e.options.History) != 1 || e.options.History[0].Content != "parent history" {
		t.Fatalf("invalid fork options %+v", e.options)
	}
	req.Context = "isolated"
	isolated, err := prepareSubagentExecution(ctx, c, req, cfg, nil, nil)
	if err != nil || len(isolated.options.History) != 0 {
		t.Fatalf("isolated options %+v, %v", isolated, err)
	}
	req.Definition = "../review"
	if _, err := prepareSubagentExecution(ctx, c, req, cfg, nil, nil); err == nil {
		t.Fatal("definition path traversal accepted")
	}
	req.Definition = "review"
	if err := os.WriteFile(path, []byte("---\nsandbox: nop\n---\nunsafe"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareSubagentExecution(ctx, c, req, cfg, nil, nil); err == nil {
		t.Fatal("definition sandbox override accepted")
	}
}

func TestSubagentStructuredOutputAndRequiredSandbox(t *testing.T) {
	c, _, _, db := newTestAgentRunController(t)
	docs := state.NewDocsRepository(newTestStore(), "author")
	backend := fmt.Sprintf("w2-subagents-test-%d", time.Now().UnixNano())
	if err := sandbox.RegisterBackend(sandbox.BackendFunc{BackendName: backend, Constructor: func(sandbox.Config) (sandbox.SandboxRunner, error) {
		return sessionRequirementRunner{driver: backend}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := state.ConfigDoc{Extra: map[string]any{"sandbox": map[string]any{"driver": backend}}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := c.applySessionsSpawn(ctx, methods.SessionsSpawnRequest{Message: "structured", Sandbox: "require", OutputSchema: []byte(`{"type":"object"}`)}, cfg, docs, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := docs.GetSession(ctx, out["session_id"].(string))
	if err != nil || !doc.SandboxRequirement.IsRequired() || doc.SandboxRequirement.Backend != backend {
		t.Fatalf("required sandbox: %+v %v", doc, err)
	}
	if rec, err := db.Wait(ctx, out["run_id"].(string)); err != nil || !strings.Contains(rec.Error, "not JSON") {
		t.Fatalf("structured outcome %+v %v", rec, err)
	}
	cfg.Extra["sandbox"] = map[string]any{"driver": "nop", "allow_unsafe_nop": true}
	if _, err := c.applySessionsSpawn(ctx, methods.SessionsSpawnRequest{Message: "no host", Sandbox: "require"}, cfg, docs, nil); err == nil {
		t.Fatal("required sandbox allowed unsafe nop")
	}
}
