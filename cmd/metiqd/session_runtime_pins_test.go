package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/store/state"
)

func TestSessionRuntimePinsSurviveReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metiq-parity-agent=w2-reasoning-pinning", "sessions.json")
	store, err := state.NewSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := json.Marshal(state.SessionEntry{})
	if err != nil || strings.Contains(string(empty), "provider_profile_id") || strings.Contains(string(empty), "model_override") {
		t.Fatalf("default session serialized a pin: %s (%v)", empty, err)
	}
	pin := state.SessionRuntimeMetadata{ProviderProfileID: "work-account", ModelOverride: "gpt-5.2"}
	entry := store.GetOrNew("session-key")
	entry.SetRuntimeMetadata(pin)
	if err := store.Put("session-key", entry); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.NewSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := reopened.Get("session-key")
	if !ok || entry.RuntimeMetadata() != pin {
		t.Fatalf("pin lost on reload: %+v", entry.RuntimeMetadata())
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.Model != pin.ModelOverride || r.Header.Get("Authorization") != "Bearer fake-pinned-key" {
			t.Error("request did not use pinned model and credential")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"pinned reply"}}]}`)
	}))
	defer srv.Close()
	t.Setenv("METIQ_W2_PINNED_TEST_KEY", "fake-pinned-key")
	cfg := state.ConfigDoc{Providers: state.ProvidersConfig{"work-account": {ProviderID: "openai", BaseURL: srv.URL, Model: "gpt-4o", APIKey: "env:METIQ_W2_PINNED_TEST_KEY"}}}
	creds := sessionProfileCredentials{rings: agent.NewProviderKeyRingRegistry()}
	base, err := agent.NewProviderRuntime(agent.EchoProvider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pinned, model, err := creds.withPin(base, cfg, "main", entry)
	if err != nil || model != pin.ModelOverride {
		t.Fatalf("pin resolution model=%q err=%v", model, err)
	}
	result, err := pinned.ProcessTurn(context.Background(), agent.Turn{UserText: "hi"})
	if err != nil || result.Text != "pinned reply" {
		t.Fatalf("pinned turn: %q (%v)", result.Text, err)
	}
	serialized, _ := json.Marshal(entry)
	if strings.Contains(string(serialized), "fake-pinned-key") || strings.Contains(string(serialized), "METIQ_W2_PINNED_TEST_KEY") {
		t.Fatal("session stores credential material")
	}
	entry.ModelOverride = "claude-sonnet-4-6"
	if _, _, err := creds.withPin(base, cfg, "main", entry); err == nil {
		t.Fatal("incompatible pin allowed")
	}
	entry.SetRuntimeMetadata(pin)
	profile := cfg.Providers["work-account"]
	profile.APIKey = "env:METIQ_W2_UNRESOLVED_KEY"
	t.Setenv("METIQ_W2_UNRESOLVED_KEY", "")
	cfg.Providers["work-account"] = profile
	if _, _, err := creds.withPin(base, cfg, "main", entry); err == nil {
		t.Fatal("unresolved pinned credential allowed")
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected provider calls: %d", calls.Load())
	}
}
