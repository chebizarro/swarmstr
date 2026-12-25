package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSetupProbeOpenAIRequiresBoundedSingleAttempt(t *testing.T) {
	calls := 0
	p := &OpenAIChatProviderChat{Model: "fixture", BaseURL: "http://fixture.invalid/v1", APIKey: "synthetic",
		Client: &http.Client{Transport: openAIRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			var data struct {
				MaxTokens int `json:"max_tokens"`
				Messages  []struct{ Role, Content string }
				Tools     []any
			}
			if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
				t.Fatal(err)
			}
			if data.MaxTokens != 16 || len(data.Messages) != 1 || data.Messages[0].Role != "user" || data.Messages[0].Content != "Reply with OK." || len(data.Tools) != 0 {
				t.Fatal("unexpected completion request shape")
			}
			return &http.Response{StatusCode: 429, Status: "429 Too Many Requests", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"raw error canary"}}`)), Request: req}, nil
		})},
	}
	if got := RunSetupProbe(context.Background(), p); got != "quota" || calls != 1 {
		t.Fatalf("code=%s, calls=%d", got, calls)
	}
}
