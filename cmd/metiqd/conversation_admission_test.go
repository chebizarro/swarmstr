package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"metiq/internal/agent"
	ctxengine "metiq/internal/context"
	"metiq/internal/store/state"
)

func TestCompactionRevisionConflictKeepsHistory(t *testing.T) {
	ctx := context.Background()
	_, transcripts, sessions := newHistoryFixture(t)
	graph, err := transcripts.EnsureGraph(ctx, "s1", "s1")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := transcripts.ListSessionPath(ctx, "s1", graph.ActiveLeafID)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := prepareConversationCheckpoint(ctx, sessions, transcripts, "s1", graph, entries, "old summary", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "s1", EntryID: "u3", Role: "user", Text: "new message", Unix: 5}); err != nil {
		t.Fatal(err)
	}
	if err := commit(); !errors.Is(err, state.ErrTranscriptRevisionConflict) {
		t.Fatalf("expected revision conflict, got %v", err)
	}
	active, session, _ := sessions.TranscriptGraph("s1")
	history, err := transcripts.ListSessionPath(ctx, "s1", active.ActiveLeafID)
	if err != nil || len(history) != len(entries)+1 || active.ActiveLeafID != "u3" || len(session.CompactionCheckpoints) != 0 {
		t.Fatalf("history or checkpoint changed: active=%+v history=%+v checkpoints=%+v err=%v", active, history, session.CompactionCheckpoints, err)
	}
	commit, err = prepareConversationCheckpoint(ctx, sessions, transcripts, "s1", active, history, "current summary", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	committed, session, _ := sessions.TranscriptGraph("s1")
	if committed.Revision != active.Revision+1 || committed.ActiveLeafID != "u3" || len(session.CompactionCheckpoints) != 1 {
		t.Fatalf("checkpoint not committed with revision: graph=%+v checkpoints=%+v", committed, session.CompactionCheckpoints)
	}
	checkpoint := session.CompactionCheckpoints[0]
	if checkpoint.FirstKeptEntry != "u2" || checkpoint.Summary != "current summary" || checkpoint.DroppedEntries != 2 {
		t.Fatalf("wrong checkpoint contents: %+v", checkpoint)
	}
}

func TestCompactionUsesAdmissionBudget(t *testing.T) {
	ctx := context.Background()
	engine := ctxengine.NewWindowedEngine(50)
	tail := ctxengine.Message{Role: "user", ID: "current", Content: "continue"}
	for _, window := range []int{4096, 32768} {
		if _, err := engine.Bootstrap(ctx, "s", []ctxengine.Message{{Role: "assistant", ID: "previous", Content: strings.Repeat("past discussion ", 900)}, tail}); err != nil {
			t.Fatal(err)
		}
		turn := agent.Turn{UserText: tail.Content, StaticSystemPrompt: strings.Repeat("policy ", 100), ContextWindowTokens: window}
		calls := 0
		projected, err := admitConversation(ctx, engine, "s", tail.ID, turn, func(budget ctxengine.ContextBudget) error {
			calls++
			if budget.WindowTokens != window || budget.FixedInputTokens <= 100 || budget.OutputReserveTokens <= 0 {
				t.Fatalf("wrong admission budget: %+v", budget)
			}
			_, err := engine.Bootstrap(ctx, "s", []ctxengine.Message{tail})
			return err
		})
		if err != nil || !agent.MustFitContext(projected) {
			t.Fatalf("window=%d: admission failed: %v", window, err)
		}
		if (window == 4096 && (calls != 1 || len(projected.History) != 0)) || (window == 32768 && (calls != 0 || len(projected.History) != 1)) {
			t.Fatalf("window=%d: compactions=%d history=%d", window, calls, len(projected.History))
		}
	}
}
