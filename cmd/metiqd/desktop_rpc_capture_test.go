package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	artifactspkg "metiq/internal/gateway/artifacts"
	"metiq/internal/gateway/channels"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

const desktopSkill = "---\nname: desktop-fixture\ndescription: Synthetic fixture\n---\nFixture only.\n"

// Record actual v4 payloads from TestLiveGatewayClientConformance. Use one
// capture per daemon executable; the input script is identical for both.
// These are server-side JSONL steps, not standalone client replay scenarios.
type desktopCapture struct {
	t         *testing.T
	data      bytes.Buffer
	normalize *strings.Replacer
	next      int
}

func newDesktopCapture(t *testing.T, root, provider, relay string) *desktopCapture {
	return desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_CAPTURE"), strings.NewReplacer(root, "/fixture", provider, "http://127.0.0.1:12345", relay, "ws://127.0.0.1:12346"))
}

func desktopCaptureAt(t *testing.T, path string, normalize *strings.Replacer) *desktopCapture {
	if path == "" {
		return nil
	}
	capture := &desktopCapture{t: t, normalize: normalize}
	t.Cleanup(func() {
		if !t.Failed() {
			if err := os.WriteFile(path, capture.data.Bytes(), 0600); err != nil {
				t.Error(err)
			}
		}
	})
	return capture
}

func (c *desktopCapture) step(step map[string]any) {
	c.t.Helper()
	step["side"], step["generation"] = "server", 1
	raw, err := json.Marshal(step)
	if err != nil {
		c.t.Fatal(err)
	}
	fmt.Fprintln(&c.data, c.normalize.Replace(string(raw)))
}

func (c *desktopCapture) record(method string, params, payload json.RawMessage, rejection *metiqclient.GatewayError) {
	c.t.Helper()
	c.next++
	id := fmt.Sprintf("rpc-%03d", c.next)
	c.step(map[string]any{"op": "expect", "id": id, "method": method, "params": params})
	reply := map[string]any{"op": "reply", "id": id}
	if rejection != nil {
		reply["error"] = rejection.Code
	} else {
		if strings.HasPrefix(method, "device.") || strings.HasPrefix(method, "node.") || strings.HasPrefix(method, "setup.") {
			var fields any
			dec := json.NewDecoder(bytes.NewReader(payload))
			dec.UseNumber()
			if err := dec.Decode(&fields); err != nil {
				c.t.Fatal(err)
			}
			redactDesktopCredentials(fields)
			raw, err := json.Marshal(fields)
			if err != nil {
				c.t.Fatal(err)
			}
			payload = raw
		}
		reply["payload"] = payload
	}
	c.step(reply)
}

// Node approval returns a token inside its node object, not at the top level.
func redactDesktopCredentials(v any) {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			switch key {
			case "code", "token", "nsec":
				v[key] = "<redacted fixture value>"
			default:
				redactDesktopCredentials(value)
			}
		}
	case []any:
		for _, value := range v {
			redactDesktopCredentials(value)
		}
	}
}

func TestDesktopCaptureRedactsNestedCredentials(t *testing.T) {
	capture := &desktopCapture{t: t, normalize: strings.NewReplacer()}
	capture.record("node.pair.approve", json.RawMessage(`{"request_id":"fixture"}`), json.RawMessage(`{"node":{"token":"synthetic-secret","node_id":"fixture-node","created_at_ms":9007199254740993}}`), nil)
	if raw := capture.data.String(); strings.Contains(raw, "synthetic-secret") || !strings.Contains(raw, "fixture-node") || !strings.Contains(raw, "9007199254740993") || !strings.Contains(raw, "redacted fixture value") {
		t.Fatal("recorder did not preserve non-secret fields while scrubbing the nested token")
	}
}

func (c *desktopCapture) event(name string, payload json.RawMessage) {
	c.step(map[string]any{"op": "push", "event": name, "payload": payload})
}

func runDesktopCapture(ctx context.Context, capture *desktopCapture, c, paired *metiqclient.Client, newIssuer func() *metiqclient.Client, provider, workspace, deviceID string) {
	t := capture.t
	call := func(method string, params any) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := c.Call(ctx, method, raw)
		var rejection *metiqclient.GatewayError
		if err != nil {
			if !errors.As(err, &rejection) {
				t.Fatalf("%s: transport: %v", method, err)
			}
			t.Logf("%s: gateway rejection %s: %s", method, rejection.Code, rejection.Message)
		}
		capture.record(method, raw, payload, rejection)
		return payload
	}
	obj := func(method, params string) json.RawMessage { return call(method, json.RawMessage(params)) }
	field := func(method string, raw json.RawMessage, key string) string {
		t.Helper()
		var fields map[string]json.RawMessage
		var value string
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if err := json.Unmarshal(fields[key], &value); err != nil || value == "" {
			t.Fatalf("%s: missing string field %s: %s", method, key, raw)
		}
		return value
	}

	for _, method := range strings.Fields(`events.list health status agents.list models.list models.authStatus
  channels.list channels.status channels.pairing.list plugins.list plugins.uiDescriptors
  plugin.approval.list question.list skills.status skills.securityVerdicts
  mcp.list environments.list node.list node.pair.list device.pair.list usage.status`) {
		obj(method, `{}`)
	}
	issuer := c
	c = paired
	obj("operator.input.list", `{}`)
	obj("operator.input.resolve", `{"id":"missing","action":"decline"}`)
	c = issuer
	obj("events.subscribe", `{"events":["sessions.changed","board.changed","cron.tick","cron.result"]}`)
	obj("events.unsubscribe", `{"events":["sessions.changed","board.changed","cron.tick","cron.result"]}`)
	obj("sessions.create", `{"key":"desktop-fixture","label":"Desktop fixture","agentId":"main","model":"lmstudio/contract-test","thinkingLevel":"low"}`)
	obj("sessions.patch", `{"key":"desktop-fixture","meta":{"model":"lmstudio/contract-test","thinking_level":"low","label":"Edited fixture"}}`)
	obj("chat.history", `{"sessionKey":"desktop-fixture","limit":2}`)
	obj("sessions.steerTarget", `{"sessionKey":"desktop-fixture"}`)
	obj("chat.steerNow", `{"sessionKey":"desktop-fixture","sessionId":"stale","runId":"stale"}`)
	obj("chat.abort", `{"sessionKey":"desktop-fixture"}`)
	obj("artifacts.list", `{"sessionKey":"desktop-fixture"}`)
	for _, method := range strings.Fields(`artifacts.get artifacts.download`) {
		obj(method, `{"sessionKey":"desktop-fixture","artifactId":"missing"}`)
	}
	obj("tasks.create", `{"task":{"task_id":"desktop-task","title":"Desktop fixture","instructions":"Fixture only","priority":"medium","status":"planned"}}`)
	obj("tasks.list", `{"limit":10}`)
	for _, method := range strings.Fields(`tasks.get tasks.doctor tasks.trace tasks.resume tasks.cancel`) {
		obj(method, `{"task_id":"desktop-task"}`)
	}
	obj("tasks.retry", `{"taskIds":["desktop-task"]}`)
	obj("tasks.dismiss", `{"taskIds":["desktop-task"]}`)
	for _, method := range strings.Fields(`taskSuggestions.accept taskSuggestions.dismiss`) {
		raw := call("taskSuggestions.create", map[string]any{"title": "Fixture suggestion", "prompt": "Fixture only", "tldr": "Fixture only", "cwd": workspace, "sessionKey": "desktop-fixture", "agentId": "main"})
		id := field("taskSuggestions.create", raw, "taskId")
		obj("taskSuggestions.list", `{"sessionKey":"desktop-fixture"}`)
		call(method, map[string]string{"taskId": id})
	}
	obj("board.get", `{"sessionKey":"desktop-fixture"}`)
	obj("board.update", `{"sessionKey":"desktop-fixture","ops":[{"kind":"tab_create","tabId":"fixture","title":"Fixture board"}]}`)
	c = newIssuer()
	obj("cron.add", `{"id":"desktop-cron","schedule":"0 0 * * *","method":"status","enabled":false}`)
	obj("cron.list", `{"limit":10}`)
	for _, method := range strings.Fields(`cron.get cron.status cron.runs`) {
		obj(method, `{"id":"desktop-cron"}`)
	}
	obj("cron.update", `{"id":"desktop-cron","schedule":"0 1 * * *"}`)
	obj("cron.history", `{"id":"desktop-cron","runAtMs":1}`)
	obj("cron.run", `{"id":"missing"}`)
	obj("cron.remove", `{"id":"desktop-cron"}`)
	obj("models.authStatus", `{"provider":"lmstudio"}`)
	obj("models.probe", `{"provider":"lmstudio","model":"contract-test"}`)
	obj("models.authLogout", `{"provider":"lmstudio"}`)
	obj("agents.create", `{"agent_id":"desktop-agent","name":"Fixture agent","model":"lmstudio/contract-test"}`)
	obj("agents.update", `{"agent_id":"desktop-agent","name":"Edited agent"}`)
	obj("agents.assign", `{"agent_id":"desktop-agent","session_id":"desktop-fixture"}`)
	obj("agents.unassign", `{"session_id":"desktop-fixture"}`)
	obj("agents.files.set", `{"agent_id":"desktop-agent","name":"AGENTS.md","content":"Fixture only"}`)
	obj("agents.files.list", `{"agent_id":"desktop-agent"}`)
	obj("agents.files.get", `{"agent_id":"desktop-agent","name":"AGENTS.md"}`)
	obj("agents.delete", `{"agent_id":"desktop-agent","delete_files":false}`)

	c = newIssuer()
	id := field("question.request", obj("question.request", `{"questions":[{"questionId":"fixture","header":"Fixture","question":"Continue?","options":[{"label":"Yes"},{"label":"No"}]}],"sessionKey":"desktop-fixture"}`), "id")
	obj("question.list", `{}`)
	call("question.get", map[string]string{"id": id})
	call("question.resolve", map[string]any{"id": id, "answers": map[string]any{"answers": map[string][]string{"fixture": {"Yes"}}}})
	id = field("plugin.approval.request", obj("plugin.approval.request", `{"pluginId":"fixture","action":"fixture.action","reason":"Synthetic approval"}`), "id")
	obj("plugin.approval.list", `{}`)
	call("plugin.approval.resolve", map[string]string{"id": id, "decision": "deny"})
	// Deliberately address absent resources where the isolated daemon has no
	// production integrations. These are rejection evidence, not success shapes.
	for _, method := range strings.Fields(`channels.start channels.stop channels.logout`) {
		obj(method, `{"channel":"missing","account_id":"fixture"}`)
	}
	for _, method := range strings.Fields(`channels.pairing.approve channels.pairing.dismiss`) {
		obj(method, `{"channel":"missing","account_id":"fixture","request_id":"missing"}`)
	}
	obj("channels.join", `{"type":"unsupported"}`)
	obj("channels.leave", `{"channel_id":"missing"}`)
	for _, method := range strings.Fields(`whatsappweb.auth_status whatsappweb.auth_qr whatsappweb.logout`) {
		obj(method, `{}`)
	}
	obj("whatsappweb.auth_pair_code", `{"phone_number":"00000000"}`)
	obj("plugins.install", `{"plugin_id":"missing","install":{}}`)
	obj("plugins.search", `{"query":"fixture","limit":2}`)
	obj("plugins.inspect", `{"pluginId":"missing"}`)
	obj("plugins.update", `{"plugin_ids":["missing"],"dry_run":true}`)
	obj("plugins.uninstall", `{"plugin_id":"missing"}`)
	obj("plugins.setEnabled", `{"pluginId":"missing","enabled":false}`)
	obj("plugins.refresh", `{}`)
	c = newIssuer()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	skill, err := zw.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(skill, strings.ReplaceAll(desktopSkill, "desktop-fixture", "desktop-upload")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	begin := call("skills.upload.begin", map[string]any{"kind": "skill-archive", "slug": "desktop-upload", "sizeBytes": archive.Len()})
	uploadID := field("skills.upload.begin", begin, "uploadId")
	call("skills.upload.chunk", map[string]any{"uploadId": uploadID, "offset": 0, "dataBase64": base64.StdEncoding.EncodeToString(archive.Bytes())})
	call("skills.upload.commit", map[string]string{"uploadId": uploadID})
	obj("skills.search", `{"query":"desktop-fixture","limit":2}`)
	obj("skills.detail", `{"slug":"desktop-fixture"}`)
	obj("skills.skillCard", `{"skill_key":"desktop-fixture"}`)
	obj("skills.update", `{"skill_key":"desktop-fixture","enabled":false}`)
	obj("skills.install", `{"name":"desktop-fixture","install_id":"missing"}`)
	c = newIssuer()
	obj("mcp.put", fmt.Sprintf(`{"server":"desktop-fixture","config":{"url":%q}}`, provider+"/mcp"))
	obj("mcp.authStatus", `{}`)
	for _, method := range strings.Fields(`mcp.get mcp.test mcp.reconnect mcp.auth.start mcp.auth.refresh mcp.auth.clear mcp.remove`) {
		obj(method, `{"server":"desktop-fixture"}`)
	}
	obj("environments.status", `{"environmentId":"missing"}`)
	obj("environments.create", `{"profileId":"missing","idempotencyKey":"fixture"}`)
	obj("environments.destroy", `{"environmentId":"missing"}`)
	obj("node.describe", `{"node_id":"missing"}`)
	for _, method := range strings.Fields(`device.pair.approve device.pair.reject node.pair.approve node.pair.reject`) {
		obj(method, `{"request_id":"missing"}`)
	}
	obj("node.pair.remove", `{"node_id":"missing"}`)
	call("device.pair.rename", map[string]string{"device_id": deviceID, "label": "Fixture desktop"})
	call("device.token.rotate", map[string]string{"device_id": deviceID, "role": "operator"})
	// Capture on the bearer connection; revoke/remove invalidate the paired client.
	call("device.token.revoke", map[string]string{"device_id": deviceID, "role": "operator"})
	call("device.pair.remove", map[string]string{"device_id": deviceID})
}

// Uses the same fixture dependencies as the existing lifecycle tests. These
// calls go through real handlers, without claiming network or Docker coverage.
func TestDesktopHandlerCapture(t *testing.T) {
	path := os.Getenv("METIQ_DESKTOP_HANDLER_CAPTURE")
	if path == "" {
		t.Skip("set METIQ_DESKTOP_HANDLER_CAPTURE to record handler responses")
	}
	workspace := t.TempDir()
	t.Setenv("METIQ_WORKSPACE", workspace)
	opts, _, _ := testOnboardingOptions(t)
	service, token, err := openOnboardingService(opts)
	if err != nil {
		t.Fatal(err)
	}
	if token == "" {
		t.Fatal("empty setup token")
	}
	capture := desktopCaptureAt(t, path, strings.NewReplacer(workspace, "/fixture/workspace", filepath.Dir(opts.BootstrapPath), "/fixture/setup", token, "<redacted fixture token>"))
	record := func(method string, params any, payload any, err error) json.RawMessage {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		raw := setupParams(t, payload)
		capture.record(method, setupParams(t, params), raw, nil)
		return raw
	}
	ctx := gatewayws.ContextWithConnectionID(gatewayws.ContextWithLocalConnection(context.Background(), true), "desktop-fixture")
	setup := controlRPCHandler{deps: controlRPCDeps{onboarding: service}}
	for _, step := range []struct {
		method string
		params any
	}{
		{methods.MethodSetupDetect, methods.SetupTokenRequest{SetupToken: token}},
		{methods.MethodSetupAuthStart, methods.SetupAuthStartRequest{SetupToken: token, Mode: "generate"}},
		{methods.MethodSetupPrepareStart, methods.SetupPrepareStartRequest{SetupToken: token, WorkspaceDir: workspace, ReadRelays: []string{"wss://read.example"}, WriteRelays: []string{"wss://write.example"}, Providers: state.ProvidersConfig{"openai": {Enabled: true, APIKey: "fixture-not-a-key", Model: "gpt-4.1"}}}},
		{methods.MethodSetupVerify, methods.SetupTokenRequest{SetupToken: token}},
		{methods.MethodSetupActivate, methods.SetupTokenRequest{SetupToken: token}},
	} {
		result, err := callSetup(t, setup, ctx, step.method, step.params, nil)
		record(step.method, step.params, result.Result, err)
	}
	ws := newControlRPCHandler(controlRPCDeps{})
	store := artifactspkg.NewStore(filepath.Join(workspace, ".metiq", "artifacts"))
	item, err := store.Put(artifactspkg.PutRequest{Type: "file", Title: "fixture.txt", MimeType: "text/plain", SessionKey: "desktop-fixture", RunID: "fixture-run", Data: []byte("fixture payload")})
	if err != nil {
		t.Fatal(err)
	}
	env, cfg := newEnvironmentsTestHandler(), environmentsTestConfig()
	surface := func(h controlRPCHandler, cfg state.ConfigDoc, method, params string) json.RawMessage {
		result, err := artifactsEnvironmentsCall(t, h, cfg, method, params)
		return record(method, json.RawMessage(params), result.Result, err)
	}
	surface(ws, state.ConfigDoc{}, methods.MethodArtifactsList, `{"sessionKey":"desktop-fixture"}`)
	for _, method := range []string{methods.MethodArtifactsGet, methods.MethodArtifactsDownload} {
		surface(ws, state.ConfigDoc{}, method, fmt.Sprintf(`{"sessionKey":"desktop-fixture","artifactId":%q}`, item.ID))
	}
	surface(env, cfg, methods.MethodEnvironmentsList, `{}`)
	raw := surface(env, cfg, methods.MethodEnvironmentsCreate, `{"profileId":"default","idempotencyKey":"desktop-fixture"}`)
	var created struct{ ID string }
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("missing environment ID: %s", raw)
	}
	for _, method := range []string{methods.MethodEnvironmentsStatus, methods.MethodEnvironmentsDestroy} {
		surface(env, cfg, method, fmt.Sprintf(`{"environmentId":%q}`, created.ID))
	}

	plugin, _ := newPluginSurfaceV4Handler(t)
	const widgetParams = `{"pluginId":"dash"}`
	out, err := pluginSurfaceCall(t, plugin, methods.MethodPluginsUIDescriptors, widgetParams, state.ConfigDoc{})
	record(methods.MethodPluginsUIDescriptors, json.RawMessage(widgetParams), out.Result, err)
	pairing, err := channels.NewPairingStore("")
	if err != nil {
		t.Fatal(err)
	}
	channel := controlRPCHandler{deps: controlRPCDeps{
		channelPairing: pairing,
		approvePairing: func(context.Context, channels.PairingRequest) error { return nil },
	}}
	for _, method := range []string{methods.MethodChannelsPairingApprove, methods.MethodChannelsPairingDismiss} {
		pending, err := pairing.UpsertObserved("telegram", "fixture", method, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		params := setupParams(t, methods.ChannelsPairingResolveRequest{Channel: "telegram", AccountID: "fixture", RequestID: pending.RequestID})
		out, handled, err := channel.handleChannelRPC(ctx, nostruntime.ControlRPCInbound{Method: method, Params: params}, method, state.ConfigDoc{})
		if !handled {
			t.Fatalf("%s was not dispatched", method)
		}
		record(method, params, out.Result, err)
	}
}
