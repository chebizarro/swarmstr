package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/pkg/metiqclient"
)

// Use the real daemon Vault adapter against an isolated loopback KV fixture.
// Neither the daemon nor this test needs access to an operator's OS vault.
func desktopSettingsVault(t *testing.T) map[string]any {
	var mu sync.Mutex
	records := make(map[string]string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "w71-fixture-vault" || !strings.HasPrefix(r.URL.Path, "/v1/secret/w71/") {
			http.Error(w, "unexpected fixture route", http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Value string `json:"value"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				http.Error(w, "invalid fixture write", 400)
				return
			}
			records[r.URL.Path] = body.Value
			w.WriteHeader(204)
		case http.MethodGet:
			value, ok := records[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"value": value}})
		case http.MethodDelete:
			delete(records, r.URL.Path)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return map[string]any{"type": "vault", "vault": map[string]any{"address": server.URL,
		"token_env": "METIQ_W71_VAULT_TOKEN", "mount": "secret", "prefix": "w71", "kv_version": 1, "allow_insecure_http": true}}
}

func verifyDesktopSettings(ctx context.Context, t *testing.T, reader *metiqclient.Client, dialAdmin func() *metiqclient.Client, cfgPath string) {
	t.Helper()
	admin := dialAdmin()
	if got, want := admin.Features().ServerVersion, os.Getenv("METIQ_W71_EXPECT_BUILD"); want != "" && got != want {
		t.Fatalf("W7.1 hello build: got %q, want %q", got, want)
	}
	const canary = "w71-write-only-canary"
	call := func(c *metiqclient.Client, method string, args any) json.RawMessage {
		t.Helper()
		reply, err := c.Call(ctx, method, setupParams(t, args))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if bytes.Contains(reply, []byte(canary)) || bytes.Contains(reply, []byte("original-fixture-credential")) {
			t.Fatalf("%s returned a credential", method)
		}
		return reply
	}
	read := func() methods.DesktopConfigSnapshot {
		t.Helper()
		var snapshot methods.DesktopConfigSnapshot
		if err := json.Unmarshal(call(reader, "config.desktopGet", struct{}{}), &snapshot); err != nil || len(snapshot.BaseHash) != 64 {
			t.Fatal("invalid config projection")
		}
		return snapshot
	}
	checkPatch := func(raw json.RawMessage, restart bool) {
		t.Helper()
		var result methods.ConfigDesktopPatchResult
		if err := json.Unmarshal(raw, &result); err != nil || !result.OK || len(result.Hash) != 64 || result.RestartPending != restart {
			t.Fatalf("unexpected patch acknowledgement: %s", raw)
		}
	}
	var schema methods.DesktopConfigSchema
	if err := json.Unmarshal(call(reader, "config.desktopSchema", struct{}{}), &schema); err != nil || schema.SchemaVersion != 1 || len(schema.Fields) < 4 {
		t.Fatal("invalid schema")
	}
	sub, err := reader.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"config.updated"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	initial := read()
	changes := func(hash string, path string, value string) map[string]any {
		return map[string]any{"baseHash": hash, "restart": "defer", "changes": []map[string]string{{"path": path, "value": value}}}
	}
	if _, err := reader.Call(ctx, "config.desktopPatch", setupParams(t, changes(initial.BaseHash, "dm.policy", "disabled"))); err == nil {
		t.Fatal("read-only operator could patch config")
	}
	checkPatch(call(admin, "config.desktopPatch", changes(initial.BaseHash, "dm.policy", "disabled")), false)
	select {
	case event, ok := <-sub.Events:
		if !ok || event.Name != "config.updated" || bytes.Contains(event.Payload, []byte("disabled")) {
			t.Fatal("invalid config invalidation")
		}
	case <-ctx.Done():
		t.Fatal("missing config invalidation")
	}
	_, err = admin.Call(ctx, "config.desktopPatch", setupParams(t, changes(initial.BaseHash, "agent.default_model", "lmstudio/w71")))
	var rejection *metiqclient.GatewayError
	if !errors.As(err, &rejection) || rejection.Code != "INVALID_REQUEST" ||
		!bytes.Contains(rejection.Details, []byte(`"resource":"config"`)) {
		t.Fatalf("missing typed conflict: %v", err)
	}
	next := read()
	if next.Values["dm.policy"] != "disabled" || next.BaseHash == initial.BaseHash {
		t.Fatal("stale projection")
	}
	checkPatch(call(admin, "config.desktopPatch", changes(next.BaseHash, "agent.default_model", "lmstudio/w71")), true)
	if config, err := os.ReadFile(cfgPath); err != nil || !bytes.Contains(config, []byte("original-fixture-credential")) {
		t.Fatal("typed config patch did not preserve provider credentials")
	}
	// Independent admin connections model separate settings visits and keep
	// each scenario within the daemon's per-connection write budget.
	admin = dialAdmin()
	const name = "METIQ_W71_FIXTURE"
	call(admin, "secrets.store.set", map[string]string{"name": name, "kind": "secret", "value": canary})
	if got := call(admin, "secrets.store.list", struct{}{}); !bytes.Contains(got, []byte(name)) {
		t.Fatal("missing vault presence")
	}
	checkPatch(call(admin, "config.desktopSetCredential", map[string]string{"baseHash": read().BaseHash, "restart": "defer",
		"kind": "provider", "target": "openai", "secretName": name}), true)
	if config, err := os.ReadFile(cfgPath); err != nil || !bytes.Contains(config, []byte("stored:"+name)) || bytes.Contains(config, []byte(canary)) {
		t.Fatal("expected only an opaque reference on disk")
	}
	_ = read()
	call(admin, "secrets.store.delete", map[string]string{"name": name})
	if got := call(admin, "secrets.store.list", struct{}{}); bytes.Contains(got, []byte(name)) {
		t.Fatal("credential was not cleared")
	}
	admin = dialAdmin()
	var plan struct {
		OK                           bool
		InFlightRuns, ActiveSessions *int
	}
	if err := json.Unmarshal(call(admin, "gateway.restart.preflight", struct{}{}), &plan); err != nil || !plan.OK || plan.InFlightRuns == nil || plan.ActiveSessions == nil {
		t.Fatal("invalid restart preflight projection")
	}
	// Last operation on this disposable daemon. The scheduler acknowledgement,
	// not an elapsed delay or an inferred process exit, qualifies this method.
	var restart struct{ Scheduled bool }
	if err := json.Unmarshal(call(admin, "gateway.restart.request", map[string]int{"delayMs": 300000}), &restart); err != nil || !restart.Scheduled {
		t.Fatal("restart was not accepted")
	}
	t.Logf("W7.1 live %s: schema, projection, invalidation, grant denial, conflict, defer, isolated Vault CRUD and provider reference, restart preflight and acceptance", admin.Features().ServerVersion)
}
