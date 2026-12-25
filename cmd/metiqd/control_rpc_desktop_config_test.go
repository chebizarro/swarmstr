package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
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
  "nostr_channels":{"account":{"kind":"test","config":{"nested":{"token":"secret-canary-channel"}}}},
  "hooks":{"token":"secret-canary-hook"},
  "extra":{"typed":{"nested":{"value":"secret-canary-nested"}},"managed_settings":{"locked_paths":["dm"]}}
 }`), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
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
			if len(out.Values) != 5 || out.BaseHash != policy.NormalizeConfig(doc).Hash() || out.Values["storage.encrypt"] != true || !strings.Contains(string(raw), `"providers.openai.api_key":{"present":true}`) {
				t.Fatalf("wrong projection: %s", raw)
			}
		case methods.DesktopConfigSchema:
			if out.SchemaVersion != 1 || len(out.Fields) != 5 {
				t.Fatalf("wrong schema: %s", raw)
			}
			for _, f := range out.Fields {
				if (strings.HasPrefix(f.Path, "dm.") || f.Sensitive) && f.Editable {
					t.Fatalf("managed or sensitive field editable: %s", f.Path)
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
