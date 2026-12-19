package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"metiq/internal/agent"
	ctxengine "metiq/internal/context"
	pluginhooks "metiq/internal/plugins/hooks"
	"metiq/internal/plugins/registry"
	"metiq/internal/store/state"
)

func compactionFixture(t *testing.T) (*state.TranscriptRepository, *state.SessionStore, *ctxengine.WindowedEngine, func() (sessionMemoryLifecycleOutcome, error)) {
	t.Helper()
	ctx := context.Background()
	_, transcripts, sessions := newHistoryFixture(t)
	engine := ctxengine.NewWindowedEngine(50)
	entries, err := transcripts.ListSessionAll(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, err := engine.Ingest(ctx, "s1", ctxengine.Message{ID: entry.EntryID, Role: entry.Role, Content: entry.Text}); err != nil {
			t.Fatal(err)
		}
	}
	// Grow durable and projected history together, leaving a short recent tail.
	for _, entry := range []state.TranscriptEntryDoc{
		{SessionID: "s1", EntryID: "u3", Role: "user", Text: "retired conversation " + strings.Repeat("past ", 1500)},
		{SessionID: "s1", EntryID: "a3", Role: "assistant", Text: "retained answer"},
		{SessionID: "s1", EntryID: "u4", Role: "user", Text: strings.Repeat("recent question ", 30)},
		{SessionID: "s1", EntryID: "a4", Role: "assistant", Text: strings.Repeat("recent answer ", 30)},
		{SessionID: "s1", EntryID: "u5", Role: "user", Text: "last prompt"},
	} {
		if _, err := transcripts.PutEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Ingest(ctx, "s1", ctxengine.Message{ID: entry.EntryID, Role: entry.Role, Content: entry.Text}); err != nil {
			t.Fatal(err)
		}
	}
	session, _ := sessions.Get("s1")
	session.SessionMemoryLastEntryID = "u3"
	if err := sessions.Put("s1", session); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "summary.md")
	if err := os.WriteFile(path, []byte("fixture summary of retired conversation"), 0600); err != nil {
		t.Fatal(err)
	}
	return transcripts, sessions, engine, func() (sessionMemoryLifecycleOutcome, error) {
		return sessionMemoryLifecycleOutcome{Path: path}, nil
	}
}

func TestCommittedTurnCompaction(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		pressure, veto, stale bool
	}{
		{name: "below threshold"},
		{name: "compacts", pressure: true},
		{name: "veto", pressure: true, veto: true},
		{name: "stale during pre hook", pressure: true, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			transcripts, sessions, engine, flush := compactionFixture(t)
			graph, _, _ := sessions.TranscriptGraph("s1")
			hooks := pluginhooks.NewHookInvoker(nil, nil)
			pre, post := make(chan pluginhooks.BeforeCompactionEvent, 1), make(chan struct{}, 1)
			hooks.RegisterNative(registry.HookBeforeCompaction, "pre", 0, func(ctx context.Context, event any) (any, error) {
				pre <- event.(pluginhooks.BeforeCompactionEvent)
				if tc.stale {
					_, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "s1", EntryID: "new", Role: "user", Text: "new revision"})
					if err != nil {
						return nil, err
					}
				}
				return map[string]any{"reject": tc.veto, "annotation": "off-turn fixture"}, nil
			})
			hooks.RegisterNative(registry.HookAfterCompaction, "post", 0, func(context.Context, any) (any, error) {
				post <- struct{}{}
				return nil, nil
			})
			turn := agent.Turn{SessionID: "s1", ContextWindowTokens: 32768}
			if tc.pressure {
				turn.ContextWindowTokens = 2048
			}
			res, err := compactCommittedConversation(ctx, engine, sessions, transcripts, turn, graph.Revision, hooks, flush)
			want := tc.pressure && !tc.veto && !tc.stale
			if (tc.stale && !errors.Is(err, state.ErrTranscriptRevisionConflict)) || (!tc.stale && err != nil) ||
				res.Compacted != want || (len(post) == 1) != want || (len(pre) == 1) != tc.pressure {
				t.Fatalf("result=%+v err=%v pre=%d post=%d", res, err, len(pre), len(post))
			}
			if len(pre) != 0 {
				if event := <-pre; event.Forced || event.Trigger != "off-turn" {
					t.Fatalf("unexpected hook event: %+v", event)
				}
			}
			_, session, _ := sessions.TranscriptGraph("s1")
			if (len(session.CompactionCheckpoints) == 1) != want {
				t.Fatalf("checkpoints: %+v", session.CompactionCheckpoints)
			}
			assembled, err := engine.Assemble(ctx, "s1", 0)
			if err != nil || (len(assembled.Messages) < 9) != want {
				t.Fatalf("projection messages=%d err=%v", len(assembled.Messages), err)
			}
		})
	}
}

func TestConversationCompactionResponseTransportParity(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","delta":"answer"}`
	const complete = `{"type":"response.completed","response":{"id":"response-1","usage":{"input_tokens":1024,"output_tokens":12}}}`
	var reference struct {
		input      string
		checkpoint state.CompactionCheckpointRef
		revision   int64
		budget     ctxengine.ContextBudget
	}
	for _, mode := range []string{"buffered", "sse", "websocket"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			requests := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				var err error
				defer func() {
					if err != nil {
						t.Errorf("fixture %s: %v", mode, err)
					}
				}()
				if mode == "websocket" {
					var ws *websocket.Conn
					ws, err = websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer ws.CloseNow()
					_, body, err = ws.Read(r.Context())
					if err != nil {
						return
					}
					requests <- string(body)
					for _, frame := range []string{delta, complete} {
						if err = ws.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
							return
						}
					}
					return
				}
				body, err = io.ReadAll(r.Body)
				if err != nil {
					return
				}
				requests <- string(body)
				if mode == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, err = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", delta, complete)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, err = io.WriteString(w, `{"id":"response-1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":1024,"output_tokens":12}}`)
			}))
			defer server.Close()

			transcripts, sessions, engine, flush := compactionFixture(t)
			provider := &agent.OpenAIResponsesProvider{BaseURL: server.URL, Client: server.Client(), Model: "gpt-4.1"}
			runtime, err := agent.NewProviderRuntime(provider, nil)
			if err != nil {
				t.Fatal(err)
			}
			turn := agent.Turn{SessionID: "s1", UserText: "next question", ContextWindowTokens: 2048}
			runtime.PrepareContextBudget(&turn)
			turn, err = admitConversation(ctx, engine, "s1", "", turn, nil, func(budget ctxengine.ContextBudget) error {
				res, err := compactConversationAt(ctx, engine, sessions, transcripts, "s1", budget, nil, true, nil, flush)
				if err == nil && !res.Compacted {
					return fmt.Errorf("fixture did not compact")
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			var result agent.TurnResult
			if mode == "buffered" {
				result, err = runtime.ProcessTurn(ctx, turn)
			} else {
				provider.Transport = agent.ResponsesTransportPolicy(mode)
				result, err = runtime.ProcessTurnStreaming(ctx, turn, func(string) {})
			}
			if err != nil || result.Text != "answer" || result.Usage.InputTokens != 1024 || result.Usage.OutputTokens != 12 {
				t.Fatalf("provider result=%+v err=%v", result, err)
			}
			graph, session, _ := sessions.TranscriptGraph("s1")
			if len(session.CompactionCheckpoints) != 1 || graph.ActiveLeafID != "u5" {
				t.Fatalf("graph=%+v checkpoints=%+v", graph, session.CompactionCheckpoints)
			}
			cp := session.CompactionCheckpoints[0]
			if cp.DroppedEntries == 0 || cp.Summary == "" || cp.SnapshotID == "" {
				t.Fatalf("incomplete checkpoint %+v", cp)
			}
			snapshot, err := transcripts.ReadSnapshot(ctx, cp.SnapshotID, "s1")
			if err != nil || len(snapshot) != 9 || snapshot[5].EntryID != "a3" {
				t.Fatalf("checkpoint snapshot: entries=%d err=%v", len(snapshot), err)
			}
			cp.SnapshotID, cp.CheckpointID, cp.CreatedAt = "", "", 0
			var input string
			select {
			case raw := <-requests:
				input = normalizeParityRequest(t, raw)
			default:
				t.Fatal("no provider request")
			}
			if strings.Contains(input, "retired conversation past") || !strings.Contains(input, "fixture summary") || !strings.Contains(input, "next question") {
				t.Fatal("projected input did not replace retired messages with the summary")
			}
			budget, _ := agent.TurnContextBudget(turn)
			if budget.EstimateScale <= 1 {
				t.Fatalf("provider usage did not calibrate: %+v", budget)
			}
			if mode == "buffered" {
				reference.input, reference.checkpoint, reference.revision, reference.budget = input, cp, graph.Revision, budget
			} else if input != reference.input || !reflect.DeepEqual(cp, reference.checkpoint) || graph.Revision != reference.revision || budget != reference.budget {
				t.Fatalf("transport diverged: input=%s checkpoint=%+v revision=%d budget=%+v", input, cp, graph.Revision, budget)
			}
		})
	}
}

func normalizeParityRequest(t *testing.T, raw string) string {
	t.Helper()
	var request struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		t.Fatal(err)
	}
	return string(request.Input)
}
