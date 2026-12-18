package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestAnthropicAPIErrorDoesNotDumpPayloads(t *testing.T) {
	const dumpPath = "/tmp/strand-api-debug.txt"
	const requestSecret = "anthropic-request-secret-sentinel"
	const responseSecret = "anthropic-response-secret-sentinel"
	const apiKey = "anthropic-api-key-sentinel"
	if _, err := os.Lstat(dumpPath); !os.IsNotExist(err) {
		t.Fatalf("cannot safely exercise legacy dump path: want absent, stat error = %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(body, []byte(requestSecret)) || r.Header.Get("x-api-key") != apiKey {
			t.Error("request did not carry the sentinel payload and API key")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, responseSecret)
	}))
	defer server.Close()

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	provider := NewAnthropicChatProvider(apiKey, WithBaseURL(server.URL))
	_, err := provider.Chat(context.Background(), []LLMMessage{{Role: "user", Content: requestSecret}}, nil, ChatOptions{})
	if err == nil {
		t.Error("expected an API error")
	}
	if _, err := os.Lstat(dumpPath); !os.IsNotExist(err) {
		t.Errorf("legacy dump path should remain absent, stat error = %v", err)
	}
	logged := logs.String()
	if !strings.Contains(logged, "anthropic: API request failed (HTTP status=400)") {
		t.Error("missing sanitized Anthropic HTTP error diagnostic")
	}
	for _, secret := range []string{requestSecret, responseSecret, apiKey} {
		if strings.Contains(logged, secret) {
			t.Error("Anthropic diagnostic logged a secret sentinel")
		}
	}
}
