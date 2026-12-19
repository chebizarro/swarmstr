package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"metiq/internal/agent"
	ctxengine "metiq/internal/context"
	"metiq/internal/gateway/methods"
	nostruntime "metiq/internal/nostr/runtime"
	pluginhooks "metiq/internal/plugins/hooks"
	"metiq/internal/plugins/registry"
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
	commit, err := prepareConversationCheckpoint(ctx, sessions, transcripts, "s1", graph, entries, "old summary", "a1", "")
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
	commit, err = prepareConversationCheckpoint(ctx, sessions, transcripts, "s1", active, history, "current summary", "a1", "")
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
		projected, err := admitConversation(ctx, engine, "s", tail.ID, turn, nil, func(budget ctxengine.ContextBudget) error {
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

func TestCompactionHooksObserveCommittedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		forced, veto, conflict bool
	}{
		{name: "manual veto", veto: true},
		{name: "forced ignores veto", forced: true, veto: true},
		{name: "manual commit"},
		{name: "failed CAS", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			invoker := pluginhooks.NewHookInvoker(nil, nil)
			before := make(chan int, 1)
			after := make(chan state.SessionEntry, 1)
			invoker.RegisterNative(registry.HookBeforeCompaction, "pre", 0, func(_ context.Context, payload any) (any, error) {
				_, session, _ := sessions.TranscriptGraph(payload.(pluginhooks.BeforeCompactionEvent).SessionID)
				before <- len(session.CompactionCheckpoints)
				return map[string]any{"reject": tc.veto, "annotation": "fixture note"}, nil
			})
			invoker.RegisterNative(registry.HookAfterCompaction, "post", 0, func(_ context.Context, payload any) (any, error) {
				_, session, _ := sessions.TranscriptGraph(payload.(pluginhooks.AfterCompactionEvent).SessionID)
				after <- session
				return map[string]any{"reject": true}, nil
			})
			res, err := runCompactionHooks(ctx, invoker, pluginhooks.BeforeCompactionEvent{
				BaseEvent: pluginhooks.BaseEvent{SessionID: "s1"}, Forced: tc.forced,
			}, func(annotation string, _ *pluginhooks.AfterCompactionEvent) (ctxengine.CompactResult, error) {
				select {
				case got := <-before:
					if got != 0 {
						t.Fatalf("pre hook saw %d checkpoints", got)
					}
				default:
					t.Fatal("flush phase started before pre hook")
				}
				commit, err := prepareConversationCheckpoint(ctx, sessions, transcripts, "s1", graph, entries, "summary", "a1", annotation)
				if err != nil {
					t.Fatal(err)
				}
				if tc.conflict {
					if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "s1", EntryID: "u3", Role: "user", Text: "new message", Unix: 5}); err != nil {
						t.Fatal(err)
					}
				}
				if err := commit(); err != nil {
					return ctxengine.CompactResult{}, err
				}
				return ctxengine.CompactResult{OK: true, Compacted: true}, nil
			})
			wantCommit := !tc.conflict && (!tc.veto || tc.forced)
			if res.Compacted != wantCommit || errors.Is(err, state.ErrTranscriptRevisionConflict) != tc.conflict {
				t.Fatalf("compaction result=%+v err=%v", res, err)
			}
			if tc.veto && !tc.forced && len(before) != 1 {
				t.Fatal("veto did not stop before flush phase")
			}
			select {
			case session := <-after:
				if !wantCommit || len(session.CompactionCheckpoints) != 1 || session.CompactionCheckpoints[0].PostCompaction["annotation"] != "fixture note" {
					t.Fatalf("observer saw unexpected checkpoints: %+v", session.CompactionCheckpoints)
				}
			default:
				if wantCommit {
					t.Fatal("missing committed observer")
				}
			}
		})
	}
}

func TestTurnPrepareMutationsAreScopedAndAdmissionIsOnce(t *testing.T) {
	ctx := context.Background()
	invoker := pluginhooks.NewHookInvoker(nil, nil)
	events := make(chan pluginhooks.AgentTurnPrepareEvent, 2)
	invoker.RegisterNative(registry.HookAgentTurnPrepare, "prepare", 0, func(_ context.Context, payload any) (any, error) {
		events <- payload.(pluginhooks.AgentTurnPrepareEvent)
		return map[string]any{"prependContext": "before", "appendContext": "after", "text": "do not rewrite"}, nil
	})
	engine := ctxengine.NewWindowedEngine(50)
	tail := ctxengine.Message{ID: "current", Role: "user", Content: "original"}
	if _, err := engine.Bootstrap(ctx, "s", []ctxengine.Message{{Role: "assistant", Content: strings.Repeat("past ", 5000)}, tail}); err != nil {
		t.Fatal(err)
	}
	turn := agent.Turn{SessionID: "s", UserText: tail.Content, Context: "base", ContextWindowTokens: 4096}
	got, err := admitConversation(ctx, engine, "s", tail.ID, turn, func(turn *agent.Turn) error {
		return preparePluginTurn(ctx, invoker, "agent", turn)
	}, func(ctxengine.ContextBudget) error {
		_, err := engine.Bootstrap(ctx, "s", []ctxengine.Message{tail})
		return err
	})
	if err != nil || got.UserText != tail.Content || got.Context != "before\n\nbase\n\nafter" || len(got.History) != 0 || len(events) != 1 {
		t.Fatalf("unexpected admitted turn: context=%q text=%q history=%d events=%d err=%v", got.Context, got.UserText, len(got.History), len(events), err)
	}
	event := <-events
	if event.Prompt != tail.Content || len(event.Messages) != 1 || event.AgentID != "agent" {
		t.Fatalf("unexpected event: %+v", event)
	}
	invoker.RegisterNative(registry.HookAgentTurnPrepare, "block", 1, func(context.Context, any) (any, error) {
		return map[string]any{"reject": true, "prependContext": "discard this"}, nil
	})
	if err := preparePluginTurn(ctx, invoker, "agent", &turn); !errors.Is(err, errPluginTurnRejected) || turn.Context != "base" {
		t.Fatalf("veto did not leave turn untouched: %v, %q", err, turn.Context)
	}
}

func TestSessionsCompactPublishesOnlyCommittedState(t *testing.T) {
	docs, transcripts, sessions := newHistoryFixture(t)
	cfg := state.ConfigDoc{}
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, transcriptRepo: transcripts, sessionStore: sessions, configState: newRuntimeConfigStore(cfg)})
	old := controlHookInvoker
	t.Cleanup(func() { controlHookInvoker = old })
	controlHookInvoker = pluginhooks.NewHookInvoker(nil, nil)
	before := make(chan pluginhooks.BeforeCompactionEvent, 1)
	after := make(chan pluginhooks.AfterCompactionEvent, 1)
	controlHookInvoker.RegisterNative(registry.HookBeforeCompaction, "pre", 0, func(_ context.Context, payload any) (any, error) {
		before <- payload.(pluginhooks.BeforeCompactionEvent)
		return map[string]any{"annotation": "manual fixture"}, nil
	})
	controlHookInvoker.RegisterNative(registry.HookAfterCompaction, "post", 0, func(_ context.Context, payload any) (any, error) {
		event := payload.(pluginhooks.AfterCompactionEvent)
		_, session, _ := sessions.TranscriptGraph(event.SessionID)
		if len(session.CompactionCheckpoints) != 1 || session.CompactionCheckpoints[0].PostCompaction["annotation"] != "manual fixture" {
			t.Errorf("observer ran before annotated checkpoint: %+v", session.CompactionCheckpoints)
		}
		after <- event
		return nil, nil
	})
	res, handled, err := h.handleSessionRPC(context.Background(), nostruntime.ControlRPCInbound{
		Method: methods.MethodSessionsCompact, Params: json.RawMessage(`{"session_id":"s1","keep":2}`),
	}, methods.MethodSessionsCompact, cfg)
	if !handled || err != nil || len(before) != 1 || len(after) != 1 {
		t.Fatalf("compact=%+v handled=%v err=%v pre=%d post=%d", res, handled, err, len(before), len(after))
	}
	pre, post := <-before, <-after
	if pre.Trigger != "manual" || pre.CompactingCount != 2 || post.CompactedCount != 2 || post.CompactSummary == "" {
		t.Fatalf("pre=%+v post=%+v", pre, post)
	}
}
