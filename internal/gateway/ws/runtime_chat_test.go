package ws

import (
	"context"
	"errors"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/store/state"
)

func TestRuntimeChatProjectionReplacementUsageAndDedicatedEvents(t *testing.T) {
	capture := &captureEmitter{}
	stream := NewChatStream(capture, "run-1", "session-1", "main")
	projection := NewRuntimeChatProjection(stream, capture, "main")
	sink := projection.RuntimeEventSink()

	sink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamStart, SessionID: "session-1", TurnID: "run-1"})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, SessionID: "session-1", TurnID: "run-1", Delta: "hel"})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventUsage, Usage: agent.TurnUsage{InputTokens: 4, OutputTokens: 2, CacheReadTokens: 1}})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventThinkingDelta, TS: 10, SessionID: "session-1", TurnID: "run-1", Delta: "reason"})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantToolCallDelta, TS: 11, SessionID: "session-1", TurnID: "run-1", ToolCallID: "call-1", ToolName: "lookup", Delta: `{"q":"x"}`})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantMessage, Message: &agent.AssistantMessage{Content: "hello"}})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})
	if capture.Count() != 5 {
		t.Fatalf("provider stream end emitted an event: %#v", capture.payloads)
	}
	projection.Finish(agent.TurnResult{Text: "hello", Usage: agent.TurnUsage{OutputTokens: 2}}, nil)

	if capture.Count() != 6 {
		t.Fatalf("event count=%d events=%#v payloads=%#v", capture.Count(), capture.events, capture.payloads)
	}
	wantEvents := []string{EventChat, EventChat, EventThinkingDelta, EventToolProgress, EventChat, EventChat}
	for i, want := range wantEvents {
		if capture.events[i] != want {
			t.Fatalf("event[%d]=%q want=%q", i, capture.events[i], want)
		}
	}
	thinking := capture.payloads[2].(ThinkingDeltaPayload)
	if thinking.Text != "reason" || thinking.TS != 10 || thinking.SessionID != "session-1" {
		t.Fatalf("thinking=%+v", thinking)
	}
	tool := capture.payloads[3].(ToolLifecyclePayload)
	if tool.ToolCallID != "call-1" || tool.ToolName != "lookup" || tool.Data.(map[string]any)["phase"] != "assistant_tool_call_delta" {
		t.Fatalf("tool delta=%+v", tool)
	}
	replacement := capture.payloads[4].(ChatDeltaEvent)
	if !replacement.Replace || replacement.DeltaText != "hello" || replacement.Seq != 2 {
		t.Fatalf("replacement=%+v", replacement)
	}
	usage := replacement.Usage.(map[string]any)
	if usage["inputTokens"] != int64(4) || usage["outputTokens"] != int64(2) || usage["cacheReadTokens"] != int64(1) {
		t.Fatalf("replacement usage=%#v", usage)
	}
	final := capture.payloads[5].(ChatFinalEvent)
	if final.Seq != 3 || final.Usage.(map[string]any)["outputTokens"] != int64(2) {
		t.Fatalf("final=%+v", final)
	}
}

func TestRuntimeChatProjectionLegacyCallbackDeduplicatesStructuredDelta(t *testing.T) {
	capture := &captureEmitter{}
	projection := NewRuntimeChatProjection(NewChatStream(capture, "run-1", "session-1", "main"), capture, "main")
	projection.Start()
	projection.LegacyDelta("hel")
	projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventStreamStart})
	projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "hel"})
	projection.LegacyDelta("lo")
	projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "lo"})
	projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantMessage, Message: &agent.AssistantMessage{Content: "hello"}})
	projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})
	projection.Finish(agent.TurnResult{Text: "hello"}, nil)

	if capture.Count() != 5 {
		t.Fatalf("event count=%d payloads=%#v", capture.Count(), capture.payloads)
	}
	for idx, want := range []string{"", "hel", "lo", "hello"} {
		if idx == 0 {
			if got := capture.payloads[idx].(ChatStatusEvent); got.Seq != 0 {
				t.Fatalf("status=%+v", got)
			}
			continue
		}
		got := capture.payloads[idx].(ChatDeltaEvent)
		if got.DeltaText != want {
			t.Fatalf("delta[%d]=%q want=%q", idx, got.DeltaText, want)
		}
	}
	if got := capture.payloads[4].(ChatFinalEvent); got.Seq != 4 {
		t.Fatalf("final=%+v", got)
	}
}

func TestRuntimeChatProjectionCallbackOnlyStillStreams(t *testing.T) {
	capture := &captureEmitter{}
	projection := NewRuntimeChatProjection(NewChatStream(capture, "run-1", "session-1", "main"), capture, "main")
	projection.Start()
	projection.LegacyDelta("callback-only")

	if capture.Count() != 2 {
		t.Fatalf("event count=%d payloads=%#v", capture.Count(), capture.payloads)
	}
	if got := capture.payloads[1].(ChatDeltaEvent); got.DeltaText != "callback-only" || got.Seq != 1 {
		t.Fatalf("delta=%+v", got)
	}
}

func TestRuntimeChatProjectionCancellationIsAbortedAndTerminal(t *testing.T) {
	capture := &captureEmitter{}
	projection := NewRuntimeChatProjection(NewChatStream(capture, "run-1", "session-1", "main"), capture, "main")
	sink := projection.RuntimeEventSink()
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamStart})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "partial"})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamError, Error: "context canceled"})
	if capture.Count() != 2 {
		t.Fatalf("provider stream error emitted an event: %#v", capture.payloads)
	}
	projection.Finish(agent.TurnResult{}, context.Canceled)
	projection.Finish(agent.TurnResult{Text: "late"}, nil)
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: "late"})
	sink(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})

	if capture.Count() != 3 {
		t.Fatalf("event count=%d payloads=%#v", capture.Count(), capture.payloads)
	}
	aborted, ok := capture.payloads[2].(ChatAbortedEvent)
	if !ok || aborted.StopReason != "canceled" || aborted.ErrorMessage != "context canceled" {
		t.Fatalf("terminal=%#v", capture.payloads[2])
	}
}

func TestChatErrorKindMapping(t *testing.T) {
	tests := []struct {
		message    string
		kind       ChatErrorKind
		stopReason string
	}{
		{"provider deadline exceeded", ChatErrorTimeout, "timeout"},
		{"HTTP 429 rate_limit exceeded", ChatErrorRateLimit, "rate_limit"},
		{"maximum context length exceeded", ChatErrorContextLength, "context_length"},
		{"request refused by safety policy", ChatErrorRefusal, "refusal"},
		{"provider exploded", ChatErrorUnknown, "provider_error"},
	}
	for _, tc := range tests {
		t.Run(tc.stopReason, func(t *testing.T) {
			capture := &captureEmitter{}
			projection := NewRuntimeChatProjection(NewChatStream(capture, "run", "session", "main"), capture, "main")
			projection.Finish(agent.TurnResult{}, errors.New(tc.message))
			if capture.Count() != 2 {
				t.Fatalf("event count=%d", capture.Count())
			}
			got := capture.payloads[1].(ChatErrorEvent)
			if got.ErrorKind != tc.kind || got.StopReason != tc.stopReason || got.ErrorMessage != tc.message {
				t.Fatalf("error=%+v", got)
			}
		})
	}
}

func TestChatAdditiveTerminalFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result agent.TurnResult
		err    error
	}{
		{"yielded", agent.TurnResult{Text: "partial work", Yielded: true}, nil},
		{"local", agent.TurnResult{LocalModelMayStillBeFinishing: true}, context.Canceled},
		{"legacy-local", agent.TurnResult{LocalModelMayStillBeFinishing: true}, errors.New("generation interrupted")},
		{"contention", agent.TurnResult{}, state.ErrTranscriptRevisionConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &captureEmitter{}
			NewRuntimeChatProjection(NewChatStream(capture, "run", "session", "main"), capture, "main").Finish(tc.result, tc.err)
			switch tc.name {
			case "yielded":
				if got := capture.payloads[1].(ChatFinalEvent); !got.Yielded {
					t.Fatal(got)
				}
			case "local", "legacy-local":
				if got := capture.payloads[1].(ChatAbortedEvent); !got.LocalModelMayStillBeFinishing || got.ErrorMessage == "" {
					t.Fatal(got)
				}
			case "contention":
				if got := capture.payloads[1].(ChatErrorEvent); got.ErrorKind != ChatErrorStateContention {
					t.Fatal(got)
				}
			}
		})
	}
}
