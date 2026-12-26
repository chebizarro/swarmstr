package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/memory"
	"metiq/internal/store/state"
)

func TestGraphPromptRecallStartupOptionAndBudget(t *testing.T) {
	ctx := context.Background()
	b, err := memory.OpenSQLiteBackend(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	const session = "graph-prompt"
	binding := memory.PartitionBinding{AgentID: "main", SessionID: session}
	key, err := binding.Key(memory.MemoryRecordScopeSession)
	if err != nil {
		t.Fatal(err)
	}
	actor := memory.GraphActor{ID: "agent:main", AgentID: "main", PartitionKey: key, SessionID: session, Now: time.Now().Add(-time.Minute)}
	apply := func(change memory.GraphChange) {
		t.Helper()
		if _, err := b.ApplyGraphMutation(ctx, memory.GraphMutation{Change: change}, actor); err != nil {
			t.Fatal(err)
		}
	}
	for id, body := range map[string]string{"seed": "cinnamon marker", "target": "unique graph-only endpoint"} {
		apply(memory.CreateGraphRecord{Record: memory.MemoryRecord{ID: id, Scope: memory.MemoryRecordScopeSession, Text: body, OriginClass: memory.MemoryOriginAgent, SessionKind: memory.MemorySessionInteractive}})
	}
	seed, _, err := b.GetMemoryRecord(ctx, "seed")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := b.GetMemoryRecord(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	apply(memory.PutGraphLink{
		Link:     memory.MemoryLink{LinkID: "link", PartitionKey: key, Kind: memory.LinkSupports, SrcLineageID: seed.LineageID, DstLineageID: target.LineageID, Producer: actor.ID, AssertionKey: "fixture"},
		Revision: memory.MemoryLinkRevision{RevisionID: "revision", LinkID: "link", State: memory.LinkActive, Confidence: 1, CreatedAt: actor.Now, Provenance: memory.GraphProvenance{SourceClass: memory.GraphSourceAgent, ActorID: actor.ID}},
	})
	access := memory.NewMemoryAccess(memory.AccessBinding{PartitionBinding: binding})
	ctx = memory.WithMemoryAccess(ctx, access)
	scope := memory.ScopedContext{AgentID: "main", SessionID: session}
	saved := controlServices
	t.Cleanup(func() { controlServices = saved })
	for _, tc := range []struct {
		name   string
		cfg    state.ConfigDoc
		window int
		want   bool
	}{
		{"default", state.ConfigDoc{}, 8192, true},
		{"disabled", state.ConfigDoc{Extra: map[string]any{"memory": map[string]any{"graph_prompt_recall": false}}}, 8192, false},
		{"budget", state.ConfigDoc{}, 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controlServices = &daemonServices{graphPromptRecallDisabled: !graphPromptRecallEnabled(tc.cfg)}
			prompt, _, sample := buildDynamicMemoryRecallContext(ctx, b, scope, session, "cinnamon", "", nil, tc.window)
			if got := strings.Contains(prompt, "unique graph-only endpoint"); got != tc.want {
				t.Fatalf("graph surfaced=%v want=%v prompt=%q", got, tc.want, prompt)
			}
			if tc.want && (sample == nil || !sample.InjectedAny || !strings.Contains(prompt, "Related through the memory graph")) {
				t.Fatalf("graph recall not accounted for: %#v", sample)
			}
			cards, err := memory.QueryAdmittedMemory(ctx, b, memory.MemoryQuery{Query: "cinnamon", Mode: memory.MemoryQueryGraph})
			if err != nil || len(cards) != 2 {
				t.Fatalf("startup option changed explicit graph mode: %v %v", cards, err)
			}
		})
	}
}
