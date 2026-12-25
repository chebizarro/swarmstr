package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"metiq/internal/config"
	"slices"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/policy"
	"metiq/internal/store/state"
)

func desktopConfigCanaryDoc(t *testing.T) state.ConfigDoc {
	t.Helper()
	var doc state.ConfigDoc
	if err := json.Unmarshal([]byte(`{
  "version":1,
  "providers":{"openai":{"api_key":"secret-canary-provider","extra":{"nested":{"api_key":"secret-canary-extra"}}}},
  "nostr_channels":{"account":{"kind":"dm","config":{"nested":{"token":"secret-canary-channel"}}}},
  "hooks":{"token":"secret-canary-hook"},
  "extra":{"typed":{"nested":{"value":"secret-canary-nested"}},"managed_settings":{"locked_paths":["dm"]}}
 }`), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func desktopPatchFixture(t *testing.T) (controlRPCHandler, *configPutFailStore, string) {
	t.Helper()
	initial := policy.NormalizeConfig(desktopConfigCanaryDoc(t))
	initial.Relays = baseConfigMutationDoc().Relays
	path := filepath.Join(t.TempDir(), "config.json")
	if err := config.WriteConfigFile(path, initial); err != nil {
		t.Fatal(err)
	}
	withRuntimeConfigFile(t, path)
	store := &configPutFailStore{testStore: newTestStore(), err: errors.New("repo unavailable")}
	repo := state.NewDocsRepository(store, "author")
	if _, err := repo.PutConfig(context.Background(), initial); err != nil {
		t.Fatal(err)
	}
	return configMutationHandler(repo, newRuntimeConfigStore(initial)), store, path
}

func submitDesktopPatch(h controlRPCHandler, hash, restart, changes string) (nostruntime.ControlRPCResult, error) {
	return h.Handle(context.Background(), nostruntime.ControlRPCInbound{
		Internal: true, Method: methods.MethodConfigDesktopPatch,
		Params: json.RawMessage(fmt.Sprintf(`{"baseHash":%q,"restart":%q,"changes":%s}`, hash, restart, changes)),
	})
}

func TestDesktopConfigPatchPreservesSecrets(t *testing.T) {
	h, store, path := desktopPatchFixture(t)
	cfg := h.deps.configState
	initial := cfg.Get()
	var applies int
	cfg.SetOnChange(func(state.ConfigDoc) {
		publishConfigUpdated(runtimeEventEmitterFunc(func(event string, payload any) {
			applies++
			raw, err := json.Marshal(payload)
			var keys map[string]json.RawMessage
			if err != nil || json.Unmarshal(raw, &keys) != nil || event != gatewayws.EventConfigUpdated || len(keys) != 1 || keys["ts_ms"] == nil {
				t.Errorf("unexpected config invalidation %q: %s", event, raw)
			}
		}))
	})
	const change = `[{"path":"storage.encrypt","value":false}]`
	store.setFailConfig(true)
	var failed *configMutationDurabilityError
	if _, err := submitDesktopPatch(h, initial.Hash(), "defer", change); !errors.As(err, &failed) || failed.Partial {
		t.Fatalf("expected repository failure with successful rollback, got %v", err)
	}
	if err := reloadRuntimeConfigFile(context.Background(), path, h.deps.docsRepo, cfg, normalizeAndValidateRuntimeConfigDoc); err != nil {
		t.Fatal(err)
	}
	if applies != 0 || cfg.Get().Hash() != initial.Hash() || readConfigFileDoc(t, path).Hash() != initial.Hash() {
		t.Fatal("failed write changed disk/runtime or published an update")
	}
	store.setFailConfig(false)
	res, err := submitDesktopPatch(h, initial.Hash(), "defer", change)
	if err != nil {
		t.Fatal(err)
	}
	want := initial
	want.Storage.Encrypt = state.BoolPtr(false)
	out := res.Result.(methods.ConfigDesktopPatchResult)
	persisted, err := h.deps.docsRepo.GetConfig(context.Background())
	if !out.OK || out.RestartPending || err != nil || out.Hash != want.Hash() || cfg.Get().Hash() != want.Hash() || readConfigFileDoc(t, path).Hash() != want.Hash() || persisted.Hash() != want.Hash() {
		t.Fatal("patch failed to preserve untouched config")
	}
	if err := reloadRuntimeConfigFile(context.Background(), path, h.deps.docsRepo, cfg, normalizeAndValidateRuntimeConfigDoc); err != nil {
		t.Fatal(err)
	}
	if _, err := submitDesktopPatch(h, out.Hash, "defer", change); err != nil {
		t.Fatal(err)
	}
	if applies != 1 {
		t.Fatalf("patch, watcher and no-op triggered %d updates, want 1", applies)
	}
}

func TestDesktopConfigPatchDeniesCrossDaemonACL(t *testing.T) {
	users := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	for i, owner := range users {
		cfg := baseConfigMutationDoc()
		cfg.Control.Admins = []state.ControlAdmin{{PubKey: owner, Methods: []string{methods.MethodConfigDesktopPatch}}}
		h := configMutationHandler(nil, newRuntimeConfigStore(cfg))
		params := json.RawMessage(fmt.Sprintf(`{"baseHash":%q,"restart":"defer","changes":[{"path":"storage.encrypt","value":false}]}`, cfg.Hash()))
		for _, caller := range []string{owner, users[1-i]} {
			ctx := gatewayws.ContextWithConnectionID(context.Background(), "fixture-connection")
			ctx = gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: caller, Scopes: []string{"operator.admin"}, ScopesEnforced: true})
			_, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Authenticated: true, FromPubKey: caller, Method: methods.MethodConfigDesktopPatch, Params: params})
			// The fixture intentionally has no repo. A local owner gets as far as
			// persistence; the other daemon's owner must be rejected earlier.
			if err == nil || (caller == owner && !strings.Contains(err.Error(), "repository")) || (caller != owner && !strings.HasPrefix(err.Error(), "forbidden:")) {
				t.Fatalf("wrong admission for daemon %d, local owner=%t: %v", i, caller == owner, err)
			}
		}
	}
}

func TestDesktopConfigConflict(t *testing.T) {
	h, _, _ := desktopPatchFixture(t)
	initial := h.deps.configState.Get().Hash()
	if _, err := submitDesktopPatch(h, initial, "defer", `[{"path":"storage.encrypt","value":false}]`); err != nil {
		t.Fatal(err)
	}
	// Even a plan that the builder would reject must instead report the stale base.
	_, err := submitDesktopPatch(h, initial, "defer", `[{"path":"dm","value":{}}]`)
	var conflict *methods.PreconditionConflictError
	if !errors.As(err, &conflict) || conflict.Resource != "config" {
		t.Fatalf("expected config conflict, got %v", err)
	}
}

func TestDesktopPatchDeferRestart(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	queue := controlServices.restartCh
	for _, restart := range []string{"defer", "schedule"} {
		res, err := submitDesktopPatch(h, h.deps.configState.Get().Hash(), restart, fmt.Sprintf(`[{"path":"agent.default_model","value":%q}]`, "test-"+restart))
		if err != nil {
			t.Fatal(err)
		}
		if !res.Result.(methods.ConfigDesktopPatchResult).RestartPending || readConfigFileDoc(t, path).Agent.DefaultModel != "test-"+restart {
			t.Fatalf("%s did not persist or report pending restart", restart)
		}
		select {
		case <-queue:
			if restart == "defer" {
				t.Fatal("defer queued a restart")
			}
		default:
			if restart == "schedule" {
				t.Fatal("schedule did not queue a restart")
			}
		}
	}
}

func TestDesktopConfigPatchRejectsNonEditableOrMalformedChanges(t *testing.T) {
	h, _, _ := desktopPatchFixture(t)
	hash := h.deps.configState.Get().Hash()
	for _, changes := range []string{
		`[]`, `[{"path":"dm","value":{}}]`, `[{"path":"dm.policy","value":"pairing"}]`,
		`[{"path":"providers.openai.api_key","value":"secret"}]`, `[{"path":"agent.default_model","value":"[REDACTED]"}]`,
		`[{"path":"storage.encrypt","value":null}]`, `[{"path":"storage.encrypt","value":"false"}]`,
		`[{"path":"storage.encrypt","value":false,"value":true}]`, `[{"path":"storage.encrypt","value":false,"extra":true}]`,
		`[{"path":"storage.encrypt","value":false},{"path":"storage.encrypt","value":true}]`,
	} {
		if _, err := submitDesktopPatch(h, hash, "defer", changes); err == nil {
			t.Fatalf("accepted %s", changes)
		}
	}
	if _, err := submitDesktopPatch(h, "", "defer", `[{"path":"storage.encrypt","value":false}]`); err == nil {
		t.Fatal("accepted missing hash")
	}
	if h.deps.configState.Get().Hash() != hash {
		t.Fatal("rejected writes changed config")
	}
}

func TestDesktopConfigReadDoesNotRequireControlAdminOnWS(t *testing.T) {
	doc := desktopConfigCanaryDoc(t)
	doc.Control.RequireAuth = true
	doc.Control.Admins = []state.ControlAdmin{{PubKey: strings.Repeat("a", 64)}}
	h := configMutationHandler(nil, newRuntimeConfigStore(doc))
	reader := strings.Repeat("b", 64)
	in := nostruntime.ControlRPCInbound{Method: methods.MethodConfigDesktopGet, Authenticated: true, FromPubKey: reader}
	if _, err := h.Handle(context.Background(), in); err == nil {
		t.Fatal("non-WS reader bypassed control ACL")
	}
	ctx := gatewayws.ContextWithConnectionID(context.Background(), "reader-connection")
	ctx = gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: reader, Scopes: []string{"operator.read"}, ScopesEnforced: true})
	if _, err := h.Handle(ctx, in); err != nil {
		t.Fatalf("admitted WS reader should not need control-admin membership: %v", err)
	}
}

func TestDesktopConfigReadsProjectOnlyVerifiedFields(t *testing.T) {
	doc := desktopConfigCanaryDoc(t)
	h := configMutationHandler(nil, newRuntimeConfigStore(doc))
	ctx := context.Background()
	for _, method := range []string{methods.MethodConfigDesktopSchema, methods.MethodConfigDesktopGet} {
		if !slices.Contains(gatewayWSMethods(doc), method) {
			t.Fatalf("missing advertised method %s", method)
		}
		if _, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: method}); err == nil {
			t.Fatalf("unauthenticated %s succeeded", method)
		}
		if _, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: method, Authenticated: true, Params: json.RawMessage(`{"includeSecrets":true}`)}); err == nil {
			t.Fatalf("nonempty %s params accepted", method)
		}
		res, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: method, Authenticated: true, Params: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(res.Result)
		if err != nil || strings.Contains(string(raw), "secret-canary") {
			t.Fatalf("invalid or unsafe %s response", method)
		}
		switch out := res.Result.(type) {
		case methods.DesktopConfigSnapshot:
			if len(out.Values) != 9 || out.Values["talk.barge_in_sensitivity"] != 0.5 || out.Values["control.enforce_user_roles"] != false || out.BaseHash != policy.NormalizeConfig(doc).Hash() || out.Values["storage.encrypt"] != true || !strings.Contains(string(raw), `"providers.openai.api_key":{"present":true}`) {
				t.Fatalf("wrong projection: %s", raw)
			}
		case methods.DesktopConfigSchema:
			if out.SchemaVersion != 1 || len(out.Fields) != 9 {
				t.Fatalf("wrong schema: %s", raw)
			}
			for _, f := range out.Fields {
				if (strings.HasPrefix(f.Path, "dm.") || f.Sensitive) && f.Editable {
					t.Fatalf("managed or sensitive field editable: %s", f.Path)
				}
				if f.Path == "control.enforce_user_roles" && (f.Type != "bool" || f.Default != false || !f.Editable || f.Restart || f.Sensitive || f.Nullable) {
					t.Fatalf("wrong live role enforcement descriptor: %+v", f)
				}
				if f.Editable && f.Default == nil {
					t.Fatalf("missing default: %s", f.Path)
				}
			}
		default:
			t.Fatalf("wrong result type %T", res.Result)
		}
	}
}
