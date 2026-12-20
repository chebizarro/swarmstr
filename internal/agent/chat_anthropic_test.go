package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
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
	statDump := func() os.FileInfo {
		t.Helper()
		info, err := os.Lstat(dumpPath)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatalf("stat legacy dump path: %v", err)
		}
		return info
	}
	before := statDump()

	// Catch new relative and OS-temp dumps without reading or mutating stale
	// artifacts left by another test process or worktree.
	sandbox := t.TempDir()
	t.Chdir(sandbox)
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, sandbox)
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
	after := statDump()
	if (before == nil) != (after == nil) || (before != nil && after != nil &&
		(!os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()))) {
		t.Error("legacy dump path was created, removed, replaced, or modified")
	}
	logged := logs.String()
	if !strings.Contains(logged, "anthropic: API request failed (HTTP status=400)") {
		t.Error("missing sanitized Anthropic HTTP error diagnostic")
	}
	secrets := []string{requestSecret, responseSecret, apiKey}
	for _, secret := range secrets {
		if strings.Contains(logged, secret) {
			t.Error("Anthropic diagnostic logged a secret sentinel")
		}
	}
	files := os.DirFS(sandbox)
	if err := fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Error("Anthropic diagnostic wrote a secret sentinel to a new file")
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect Anthropic temp artifacts: %v", err)
	}
}
