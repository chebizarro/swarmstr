package ws

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"metiq/internal/gateway/protocol"
)

type chatContract struct {
	Required []string `json:"required"`
	Optional []string `json:"optional"`
}

func TestChatEventVariantsMatchOpenClawClosedUnion(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "openclaw_chat_event_contracts.json"))
	if err != nil {
		t.Fatalf("read contract: %v", err)
	}
	contracts := map[string]chatContract{}
	if err := json.Unmarshal(raw, &contracts); err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	base := ChatEventBase{RunID: "run-1", SessionKey: "session-1", AgentID: "main", SpawnedBy: "parent", Seq: 2}
	samples := map[string]any{
		"status":  ChatStatusEvent{ChatEventBase: base, State: ChatStateStatus, Phase: ChatPhaseStartingModel},
		"delta":   ChatDeltaEvent{ChatEventBase: base, State: ChatStateDelta, DeltaText: "hi", Replace: true, Message: ChatAssistantMessage("hi"), Usage: map[string]any{"outputTokens": 1}},
		"final":   ChatFinalEvent{ChatEventBase: base, State: ChatStateFinal, Message: ChatAssistantMessage("hi"), Usage: map[string]any{"outputTokens": 1}, StopReason: "model_text", Yielded: true},
		"aborted": ChatAbortedEvent{ChatEventBase: base, State: ChatStateAborted, Message: ChatAssistantMessage("partial"), ErrorMessage: "stopped", StopReason: "canceled"},
		"error":   ChatErrorEvent{ChatEventBase: base, State: ChatStateError, ErrorMessage: "failed", ErrorKind: ChatErrorTimeout, Usage: map[string]any{"inputTokens": 1}, StopReason: "timeout"},
	}
	for state, sample := range samples {
		t.Run(state, func(t *testing.T) {
			data, err := json.Marshal(sample)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			obj := map[string]any{}
			if err := json.Unmarshal(data, &obj); err != nil {
				t.Fatalf("decode: %v", err)
			}
			contract := contracts[state]
			allowed := map[string]struct{}{}
			for _, key := range append(contract.Required, contract.Optional...) {
				allowed[key] = struct{}{}
			}
			for _, key := range contract.Required {
				if _, ok := obj[key]; !ok {
					t.Fatalf("missing required key %q: %s", key, data)
				}
			}
			for key := range obj {
				if _, ok := allowed[key]; !ok {
					t.Fatalf("key %q is outside closed %s schema: %s", key, state, data)
				}
			}
			if obj["state"] != state {
				t.Fatalf("state = %#v, want %q", obj["state"], state)
			}
		})
	}
}

func TestChatStreamSequenceAndFirstTerminalWins(t *testing.T) {
	capture := &captureEmitter{}
	stream := NewChatStream(capture, "run-1", "session-1", "main")
	stream.Status(ChatPhasePreparingContext)
	stream.Delta("hel", false)
	stream.Delta("hello", true)
	stream.Final(ChatAssistantMessage("hello"), ChatUsage(2, 3), "model_text", false)
	stream.Error(nil, "late", ChatErrorUnknown, nil, "")

	if capture.Count() != 4 {
		t.Fatalf("event count = %d, want 4", capture.Count())
	}
	for i, event := range capture.events {
		if event != EventChat {
			t.Fatalf("event[%d] = %q, want chat", i, event)
		}
		base := chatEventBaseForTest(t, capture.payloads[i])
		if base.Seq != i || base.RunID != "run-1" || base.SessionKey != "session-1" {
			t.Fatalf("payload[%d] base = %+v", i, base)
		}
	}
	if delta, ok := capture.payloads[2].(ChatDeltaEvent); !ok || !delta.Replace || delta.DeltaText != "hello" {
		t.Fatalf("replacement delta = %#v", capture.payloads[2])
	}
}

func TestChatStreamConcurrentSequenceIsMonotonic(t *testing.T) {
	capture := &lockedCaptureEmitter{}
	stream := NewChatStream(capture, "run-1", "session-1", "main")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream.Delta("x", false)
		}()
	}
	wg.Wait()
	for i, payload := range capture.payloads {
		if base := chatEventBaseForTest(t, payload); base.Seq != i {
			t.Fatalf("payload[%d] seq = %d", i, base.Seq)
		}
	}
}

func TestChatDeltaCoalescingReplaceSemantics(t *testing.T) {
	c := &client{id: "c1", subscriptions: map[string]struct{}{EventChat: {}}, eventQueue: make(chan any, 4), eventDone: make(chan struct{})}
	r := &Runtime{opts: RuntimeOptions{DeltaCoalesceInterval: time.Hour}, clients: map[string]*client{"c1": c}, chatCoalesce: map[string]*chatChunkCoalescer{}}
	base := ChatEventBase{RunID: "run", SessionKey: "session"}
	r.Broadcast(EventChat, ChatDeltaEvent{ChatEventBase: base, State: ChatStateDelta, DeltaText: "old"})
	base.Seq++
	r.Broadcast(EventChat, ChatDeltaEvent{ChatEventBase: base, State: ChatStateDelta, DeltaText: "new", Replace: true})
	base.Seq++
	r.Broadcast(EventChat, ChatDeltaEvent{ChatEventBase: base, State: ChatStateDelta, DeltaText: "!", Replace: false})
	r.flushCoalescedChatChunk(chatChunkCoalesceKey("session", "run"))
	frame := (<-c.eventQueue).(map[string]any)
	got := frame["payload"].(ChatDeltaEvent)
	if got.DeltaText != "new!" || !got.Replace || got.Seq != 2 {
		t.Fatalf("coalesced replacement = %+v", got)
	}
}

func TestChatEmptyDeltaDelivery(t *testing.T) {
	for _, mode := range []struct {
		name     string
		interval time.Duration
	}{{"immediate", 0}, {"coalesced", time.Hour}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				replace  bool
				terminal bool
			}{{"empty_append", false, false}, {"empty_replace", true, false}, {"replace_then_terminal", true, true}} {
				t.Run(tc.name, func(t *testing.T) {
					c := &client{id: "c1", subscriptions: map[string]struct{}{EventChat: {}}, eventQueue: make(chan any, 4), eventDone: make(chan struct{})}
					r := &Runtime{opts: RuntimeOptions{DeltaCoalesceInterval: mode.interval}, clients: map[string]*client{"c1": c}, chatCoalesce: map[string]*chatChunkCoalescer{}}
					stream := NewChatStream(NewRuntimeEmitter(r), "run", "session", "main")
					key := chatChunkCoalesceKey("session", "run")
					t.Cleanup(func() { r.flushCoalescedChatChunk(key) })
					seq := 0
					if tc.terminal {
						stream.Delta("discard this draft", false)
						seq++
						if mode.interval == 0 {
							if len(c.eventQueue) != 1 {
								t.Fatal("expected the immediate draft before the clear")
							}
							<-c.eventQueue
						}
					}
					stream.Delta("", tc.replace)
					if tc.terminal {
						stream.Final(nil, nil, "model_text", false)
					} else {
						r.flushCoalescedChatChunk(key)
					}
					want := 0
					if tc.replace {
						want++
					}
					if tc.terminal {
						want++
					}
					if got := len(c.eventQueue); got != want {
						t.Fatalf("queued %d events, want %d", got, want)
					}
					if !tc.replace {
						stream.Status(ChatPhaseStartingModel)
						if len(c.eventQueue) != 1 {
							t.Fatal("expected only the status frame")
						}
						status := (<-c.eventQueue).(map[string]any)["payload"].(ChatStatusEvent)
						if status.Seq != 0 {
							t.Fatalf("empty append consumed a sequence number: status=%+v", status)
						}
						return
					}
					first := (<-c.eventQueue).(map[string]any)["payload"]
					clear, ok := first.(ChatDeltaEvent)
					if !ok || !clear.Replace || clear.DeltaText != "" || clear.Seq != seq {
						t.Fatalf("expected empty replacement at seq %d, got %#v", seq, first)
					}
					if tc.terminal {
						second := (<-c.eventQueue).(map[string]any)["payload"]
						if terminal, ok := second.(ChatFinalEvent); !ok || terminal.Seq != seq+1 {
							t.Fatalf("expected final after replacement, got %#v", second)
						}
					}
				})
			}
		})
	}
}

func TestChatMetadataOnlyDeltaDelivery(t *testing.T) {
	message, usage := ChatAssistantMessage("snapshot"), ChatUsage(2, 3)
	for _, mode := range []struct {
		name     string
		interval time.Duration
	}{{"immediate", 0}, {"coalesced", time.Hour}} {
		t.Run(mode.name, func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				message, usage any
			}{{"message", message, nil}, {"usage", nil, usage}} {
				t.Run(tc.name, func(t *testing.T) {
					r, c, stream, flush := newChatMetadataTestStream(t, mode.interval)
					stream.DeltaWithMetadata("", false, tc.message, tc.usage)
					if mode.interval > 0 {
						if len(c.eventQueue) != 0 {
							t.Fatal("delta emitted before flush")
						}
						r.flushCoalescedChatChunk(flush)
					}
					assertChatMetadataDelta(t, c, 0, "", false, tc.message, tc.usage)
					if len(c.eventQueue) != 0 {
						t.Fatal("unexpected extra frame")
					}
				})
			}
		})
	}
}

func TestChatCoalescingMergesMetadataSnapshots(t *testing.T) {
	r, c, stream, key := newChatMetadataTestStream(t, time.Hour)
	message, usage := ChatAssistantMessage("latest"), ChatUsage(2, 5)
	stream.Delta("discard", false)
	stream.DeltaWithMetadata("", false, ChatAssistantMessage("old"), ChatUsage(2, 1))
	stream.Delta("replace", true)
	stream.DeltaWithMetadata("", false, message, nil)
	stream.DeltaWithMetadata("", false, nil, usage)
	stream.Delta("+append", false)
	r.flushCoalescedChatChunk(key)
	assertChatMetadataDelta(t, c, 5, "replace+append", true, message, usage)

	// A new window does not inherit the previous window's metadata.
	stream.Delta("next", false)
	r.flushCoalescedChatChunk(key)
	assertChatMetadataDelta(t, c, 6, "next", false, nil, nil)
	if len(c.eventQueue) != 0 {
		t.Fatal("unexpected extra frame")
	}
}

func TestChatMetadataDeltaPrecedesTerminal(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		name := "terminal_flush"
		if concurrent {
			name = "concurrent_flush"
		}
		t.Run(name, func(t *testing.T) {
			r, c, stream, key := newChatMetadataTestStream(t, time.Hour)
			usage := ChatUsage(2, 5)
			stream.DeltaWithMetadata("", false, nil, usage)
			if concurrent {
				start, done := make(chan struct{}), make(chan struct{})
				go func() {
					<-start
					r.flushCoalescedChatChunk(key)
					close(done)
				}()
				close(start)
				stream.Final(nil, nil, "model_text", false)
				<-done
			} else {
				stream.Final(nil, nil, "model_text", false)
			}
			assertChatMetadataDelta(t, c, 0, "", false, nil, usage)
			if len(c.eventQueue) != 1 {
				t.Fatalf("expected one terminal frame, got %d frames", len(c.eventQueue))
			}
			payload := (<-c.eventQueue).(map[string]any)["payload"]
			if final, ok := payload.(ChatFinalEvent); !ok || final.Seq != 1 {
				t.Fatalf("expected final at seq 1, got %#v", payload)
			}
		})
	}
}

func newChatMetadataTestStream(t *testing.T, interval time.Duration) (*Runtime, *client, *ChatStream, string) {
	t.Helper()
	c := &client{id: "c1", subscriptions: map[string]struct{}{EventChat: {}}, eventQueue: make(chan any, 8), eventDone: make(chan struct{})}
	r := &Runtime{opts: RuntimeOptions{DeltaCoalesceInterval: interval}, clients: map[string]*client{"c1": c}, chatCoalesce: map[string]*chatChunkCoalescer{}}
	key := chatChunkCoalesceKey("session", "run")
	t.Cleanup(func() { r.flushCoalescedChatChunk(key) })
	return r, c, NewChatStream(NewRuntimeEmitter(r), "run", "session", "main"), key
}

func assertChatMetadataDelta(t *testing.T, c *client, seq int, text string, replace bool, message, usage any) {
	t.Helper()
	select {
	case frame := <-c.eventQueue:
		payload := frame.(map[string]any)["payload"]
		got, ok := payload.(ChatDeltaEvent)
		if !ok || got.Seq != seq || got.DeltaText != text || got.Replace != replace ||
			!reflect.DeepEqual(got.Message, message) || !reflect.DeepEqual(got.Usage, usage) {
			t.Fatalf("delta = %#v, want seq=%d text=%q replace=%t message=%#v usage=%#v", payload, seq, text, replace, message, usage)
		}
	default:
		t.Fatal("missing chat delta")
	}
}

func TestChatTerminalFlushesPendingDeltaFirst(t *testing.T) {
	c := &client{id: "c1", subscriptions: map[string]struct{}{EventChat: {}}, eventQueue: make(chan any, 4), eventDone: make(chan struct{})}
	r := &Runtime{opts: RuntimeOptions{DeltaCoalesceInterval: time.Hour}, clients: map[string]*client{"c1": c}, chatCoalesce: map[string]*chatChunkCoalescer{}}
	base := ChatEventBase{RunID: "run", SessionKey: "session"}
	r.Broadcast(EventChat, ChatDeltaEvent{ChatEventBase: base, State: ChatStateDelta, DeltaText: "pending"})
	base.Seq++
	r.Broadcast(EventChat, ChatFinalEvent{ChatEventBase: base, State: ChatStateFinal, Message: ChatAssistantMessage("pending")})

	first := (<-c.eventQueue).(map[string]any)["payload"]
	second := (<-c.eventQueue).(map[string]any)["payload"]
	if delta, ok := first.(ChatDeltaEvent); !ok || delta.DeltaText != "pending" {
		t.Fatalf("first event=%#v want pending delta", first)
	}
	if _, ok := second.(ChatFinalEvent); !ok {
		t.Fatalf("second event=%#v want final", second)
	}
}

func TestSessionSubscribeLifecycleUsesConnectionSubscriptions(t *testing.T) {
	r := &Runtime{opts: RuntimeOptions{Events: []string{EventChat, EventChatMessage, EventAgentStatus, EventToolStart}}}
	c := &client{subscriptions: map[string]struct{}{}}
	handled, payload, shape := r.handleInternalRequest(c, protocol.RequestFrame{Method: MethodSessionsSubscribe, Params: json.RawMessage(`{}`)})
	if !handled || shape != nil {
		t.Fatalf("subscribe handled=%v error=%+v", handled, shape)
	}
	result := payload.(map[string]any)
	if result["subscribed"] != true || !c.isSubscribed(EventChat) || !c.isSubscribed(EventToolStart) {
		t.Fatalf("subscribe result=%#v subscriptions=%v", result, c.listSubscriptions())
	}
	if c.isSubscribed(EventToolResult) {
		t.Fatal("must not subscribe to an event the server does not advertise")
	}

	handled, payload, shape = r.handleInternalRequest(c, protocol.RequestFrame{Method: MethodSessionsUnsubscribe, Params: json.RawMessage(`{}`)})
	if !handled || shape != nil || payload.(map[string]any)["subscribed"] != false {
		t.Fatalf("unsubscribe handled=%v payload=%#v error=%+v", handled, payload, shape)
	}
	if c.isSubscribed(EventChat) || c.isSubscribed(EventToolStart) {
		t.Fatalf("session subscriptions were not removed: %v", c.listSubscriptions())
	}
}

type lockedCaptureEmitter struct {
	mu       sync.Mutex
	payloads []any
}

func (c *lockedCaptureEmitter) Emit(_ string, payload any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payloads = append(c.payloads, payload)
}

func chatEventBaseForTest(t *testing.T, payload any) ChatEventBase {
	t.Helper()
	switch p := payload.(type) {
	case ChatStatusEvent:
		return p.ChatEventBase
	case ChatDeltaEvent:
		return p.ChatEventBase
	case ChatFinalEvent:
		return p.ChatEventBase
	case ChatAbortedEvent:
		return p.ChatEventBase
	case ChatErrorEvent:
		return p.ChatEventBase
	default:
		t.Fatalf("unexpected chat payload %T", payload)
		return ChatEventBase{}
	}
}
