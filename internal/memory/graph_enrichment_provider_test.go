package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"metiq/internal/agent"
)

func TestGraphEnrichmentProviderUsesOneBoundedToolFreeRequest(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if body["tools"] != nil || strings.Contains(string(body["messages"]), "chat-only-canary") || body["response_format"] == nil {
			t.Errorf("non-isolated payload: %v", body)
		}
		limit := body["max_tokens"]
		if limit == nil {
			limit = body["max_completion_tokens"]
		}
		if string(limit) != "1024" {
			t.Errorf("provider token cap not applied: %s", limit)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":{"message":"overloaded"}}`)
			return
		}
		fmt.Fprintf(w, `{"id":"fixture","object":"chat.completion","model":"gpt-4.1","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, noGraphExtraction)
	}))
	defer srv.Close()
	rt, err := agent.NewProviderRuntime(&agent.OpenAIChatProvider{BaseURL: srv.URL, APIKey: "fixture", Model: "gpt-4.1", Client: srv.Client()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider := NewGraphEnrichmentProvider(rt)
	if provider == nil {
		t.Fatal("configured provider unavailable")
	}
	payload := enrichmentExtractInput{Source: enrichmentExcerpt{ID: "test", Text: "text"}, Targets: []enrichmentExcerpt{}}
	if _, err := provider.completeEnrichment(t.Context(), "extract", payload); err == nil || attempts.Load() != 1 {
		t.Fatalf("provider retried within one attempt: count %d err %v", attempts.Load(), err)
	}
	raw, err := provider.completeEnrichment(t.Context(), "extract", payload)
	if err != nil || raw != noGraphExtraction || attempts.Load() != 2 {
		t.Fatalf("provider completion: %s %v", raw, err)
	}
}

func TestGraphEnrichmentProviderNotInferredFromLegacySwitch(t *testing.T) {
	t.Setenv(EnvMemoryModelExtraction, "true")
	rt, err := agent.NewProviderRuntime(agent.UnconfiguredProvider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if NewGraphEnrichmentProvider(rt) != nil {
		t.Fatal("legacy extraction switch configured graph provider")
	}
}

func TestGraphEnrichmentFourAttemptsAcrossTwoStages(t *testing.T) {
	eachEnrichmentAuthority(t, func(t *testing.T, f graphContractFixture, s enrichmentStore) {
		now := time.Now().UTC().Truncate(time.Second)
		seedEnrichmentTest(t, s)
		r := enrichmentWrite(t, f, "RetryBoth", "Piano concerto", enrichmentPartition, now)
		calls := 0
		w := enrichmentWorker{s: s, now: func() time.Time { return now }, limit: 24, model: enrichmentFixtureModel(func(_ context.Context, stage string, input any) (string, error) {
			calls++
			switch calls {
			case 1, 3:
				return "", context.Canceled
			case 2:
				if stage != "extract" {
					t.Fatal(stage)
				}
				return `{"mentions":[{"start":0,"end":5,"kind":"tool","confidence":1}],"links":[]}`, nil
			case 4:
				if stage != "resolve" {
					t.Fatal(stage)
				}
				return resolveNewFixture(r.ID), nil
			default:
				t.Fatal("attempt budget exceeded")
			}
			return "", nil
		})}
		runEnrichmentStep(t, &w)
		if due := runEnrichmentStep(t, &w); !due.Equal(now.Add(time.Minute)) {
			t.Fatalf("extraction retry due: %v", due)
		}
		now = now.Add(time.Minute)
		runEnrichmentStep(t, &w)
		runEnrichmentStep(t, &w)
		if due := runEnrichmentStep(t, &w); !due.Equal(now.Add(time.Minute)) {
			t.Fatalf("resolution retry due: %v", due)
		}
		now = now.Add(time.Minute)
		runEnrichmentStep(t, &w)
		if due := runEnrichmentStep(t, &w); !due.IsZero() || calls != 4 {
			t.Fatalf("fifth attempt: calls=%d due=%v", calls, due)
		}
	})
}
