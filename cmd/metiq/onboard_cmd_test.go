package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"metiq/internal/config"
)

type fakeSetupCall struct {
	method string
	params map[string]any
}

type fakeSetupCaller struct {
	calls     []fakeSetupCall
	responses map[string][]string // method → queued JSON results
}

func (f *fakeSetupCaller) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	raw, _ := json.Marshal(params)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	f.calls = append(f.calls, fakeSetupCall{method, m})
	queue := f.responses[method]
	if len(queue) == 0 {
		return nil, fmt.Errorf("unexpected call %s", method)
	}
	f.responses[method] = queue[1:]
	if strings.HasPrefix(queue[0], "ERR:") {
		return nil, fmt.Errorf("%s", strings.TrimPrefix(queue[0], "ERR:"))
	}
	return json.RawMessage(queue[0]), nil
}

func (f *fakeSetupCaller) methods() []string {
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.method
	}
	return out
}

func testPrompter(input string) (*prompter, *bytes.Buffer) {
	var out bytes.Buffer
	return newPrompter(strings.NewReader(input), &out), &out
}

func TestOnboardWizardGenerateFlow(t *testing.T) {
	f := &fakeSetupCaller{responses: map[string][]string{
		"setup.detect":        {`{"phase":"","sealed":false}`},
		"setup.auth.start":    {`{"ok":true,"public_key":"pk1","nsec":"nsec1secret"}`},
		"setup.prepare.start": {`{"ok":true,"revision":"r1"}`},
		"setup.verify":        {`{"ready":true,"checks":[{"name":"relay","ok":true}]}`},
		"setup.activate":      {`{"ok":true,"activated":true,"public_key":"pk1"}`},
	}}
	input := strings.Join([]string{
		"1",                    // generate
		"y",                    // backed up nsec
		"wss://r1, wss://r2",   // read relays
		"",                     // write relays default to read
		"/work",                // workspace
		"anthropic",            // provider
		"sk-test",              // api key (non-tty → plain line)
		"",                     // model
		"udp:203.0.113.7:7444", // endpoint
	}, "\n") + "\n"
	p, out := testPrompter(input)
	if err := onboardWizard(context.Background(), p, f, "tok", onboardOptions{}); err != nil {
		t.Fatalf("wizard: %v\n%s", err, out)
	}
	want := []string{"setup.detect", "setup.auth.start", "setup.prepare.start", "setup.verify", "setup.activate"}
	if got := f.methods(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for _, c := range f.calls {
		if c.params["setup_token"] != "tok" {
			t.Fatalf("%s missing setup token: %v", c.method, c.params)
		}
	}
	if f.calls[1].params["mode"] != "generate" {
		t.Fatalf("auth mode = %v", f.calls[1].params["mode"])
	}
	prep := f.calls[2].params
	if fmt.Sprint(prep["read_relays"]) != "[wss://r1 wss://r2]" || fmt.Sprint(prep["write_relays"]) != "[wss://r1 wss://r2]" {
		t.Fatalf("relays = %v / %v", prep["read_relays"], prep["write_relays"])
	}
	if prep["workspace_dir"] != "/work" {
		t.Fatalf("workspace = %v", prep["workspace_dir"])
	}
	providers := prep["providers"].(map[string]any)
	if providers["anthropic"].(map[string]any)["api_key"] != "sk-test" {
		t.Fatalf("providers = %v", providers)
	}
	advert := prep["capability_advert"].(map[string]any)
	ep := advert["endpoints"].([]any)[0].(map[string]any)
	if ep["transport"] != "udp" || ep["addr"] != "203.0.113.7:7444" {
		t.Fatalf("advert = %v", advert)
	}
	if !strings.Contains(out.String(), "nsec1secret") || !strings.Contains(out.String(), "Metiq activated") {
		t.Fatalf("output missing nsec backup or activation:\n%s", out)
	}
}

func TestOnboardWizardResumesAfterIdentityAndRetriesVerification(t *testing.T) {
	f := &fakeSetupCaller{responses: map[string][]string{
		"setup.detect":        {`{"phase":"identity","identity":{"mode":"import_nsec","public_key":"pk2"}}`},
		"setup.prepare.start": {`{"ok":true}`, `{"ok":true}`},
		"setup.verify": {
			`{"ready":false,"checks":[{"name":"relay wss://bad","ok":false,"details":{"error":"EOSE not received"}}]}`,
			`{"ready":true,"checks":[]}`,
		},
		"setup.activate": {`{"activated":true,"public_key":"pk2"}`},
	}}
	round := []string{"wss://bad", "", "", "openai", "k", "gpt-4.1", "nat", "", "stun.example.org:3478"}
	input := strings.Join(append(append(round, "y"), round...), "\n") + "\n"
	p, out := testPrompter(input)
	if err := onboardWizard(context.Background(), p, f, "tok", onboardOptions{}); err != nil {
		t.Fatalf("wizard: %v\n%s", err, out)
	}
	if strings.Contains(strings.Join(f.methods(), ","), "setup.auth.start") {
		t.Fatalf("resumed identity must not call auth.start: %v", f.methods())
	}
	if !strings.Contains(out.String(), "✗ relay wss://bad: EOSE not received") {
		t.Fatalf("failed check not reported:\n%s", out)
	}
	advert := f.calls[1].params["capability_advert"].(map[string]any)
	if fmt.Sprint(advert["signalRelays"]) != "[wss://bad]" || fmt.Sprint(advert["stunServers"]) != "[stun.example.org:3478]" {
		t.Fatalf("nat advert = %v", advert)
	}
}

func TestOnboardWizardActivatesWhenAlreadyVerified(t *testing.T) {
	f := &fakeSetupCaller{responses: map[string][]string{
		"setup.detect":   {`{"identity":{"mode":"generate","public_key":"pk"},"prepared":true,"can_activate":true}`},
		"setup.activate": {`{"activated":true,"public_key":"pk"}`},
	}}
	p, _ := testPrompter("")
	if err := onboardWizard(context.Background(), p, f, "tok", onboardOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.methods(), ","); got != "setup.detect,setup.activate" {
		t.Fatalf("calls = %s", got)
	}
}

func TestOnboardWizardRejectsSealedAndClosedInput(t *testing.T) {
	f := &fakeSetupCaller{responses: map[string][]string{"setup.detect": {`{"sealed":true}`}}}
	p, _ := testPrompter("")
	if err := onboardWizard(context.Background(), p, f, "tok", onboardOptions{}); err == nil || !strings.Contains(err.Error(), "sealed") {
		t.Fatalf("err = %v", err)
	}
	f = &fakeSetupCaller{responses: map[string][]string{"setup.detect": {`{}`}}}
	p, _ = testPrompter("")
	if err := onboardWizard(context.Background(), p, f, "tok", onboardOptions{}); err == nil || !strings.Contains(err.Error(), "interactive input") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseFirstRunLine(t *testing.T) {
	tok, url := parseFirstRunLine("2026/12/20 10:00:00 METIQ FIRST-RUN SETUP TOKEN: abc123 ")
	if tok != "abc123" || url != "" {
		t.Fatalf("token line → %q %q", tok, url)
	}
	tok, url = parseFirstRunLine("Metiq first-run onboarding gateway: ws://127.0.0.1:5555/ws")
	if tok != "" || url != "ws://127.0.0.1:5555/ws" {
		t.Fatalf("gateway line → %q %q", tok, url)
	}
	if tok, url = parseFirstRunLine("some other log"); tok != "" || url != "" {
		t.Fatalf("noise line → %q %q", tok, url)
	}
}

func TestBuildCapabilityAdvertRejectsMalformedEndpoint(t *testing.T) {
	p, _ := testPrompter("")
	if _, err := buildCapabilityAdvert(p, "203.0.113.7", nil); err == nil {
		t.Fatal("expected error for endpoint without transport")
	}
}

func TestBootstrapHasIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.json")
	if ok, err := bootstrapHasIdentity(path); ok || err != nil {
		t.Fatalf("missing file → %v %v", ok, err)
	}
	if err := os.WriteFile(path, []byte(`{"relays":["wss://r"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := bootstrapHasIdentity(path); ok {
		t.Fatal("draft without key reported as onboarded")
	}
	if err := os.WriteFile(path, []byte(`{"signer_url":"bunker://x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := bootstrapHasIdentity(path); !ok {
		t.Fatal("signer_url not treated as identity")
	}
}

func TestOnboardRefusesInterruptedStateWithoutToken(t *testing.T) {
	dir := t.TempDir()
	bs := filepath.Join(dir, "bootstrap.json")
	if err := os.WriteFile(bs+".onboarding.json", []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, _ := testPrompter("")
	err := onboardFirstRun(context.Background(), p, onboardOptions{bootstrap: bs, config: filepath.Join(dir, "c.json")})
	if err == nil || !strings.Contains(err.Error(), "--setup-token") {
		t.Fatalf("err = %v", err)
	}
}

func TestStartFirstRunDaemonRelaysSignerApprovalLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake metiqd is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "metiqd")
	// The approval link precedes the announcements, so it is relayed before startup returns.
	script := fmt.Sprintf("#!/bin/sh\necho '2026/12/23 10:00:00 %shttps://signer.example/approve?id=1' >&2\necho '%stok' >&2\necho '%sws://127.0.0.1:1/ws' >&2\n",
		config.NIP46AuthURLMarker, firstRunTokenMarker, firstRunGatewayMarker)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var notice bytes.Buffer
	d, err := startFirstRunDaemon(context.Background(), bin, filepath.Join(dir, "bootstrap.json"), filepath.Join(dir, "config.json"), true, &notice)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	if d.setupToken != "tok" || d.wsURL != "ws://127.0.0.1:1/ws" {
		t.Fatalf("announcement = %q %q", d.setupToken, d.wsURL)
	}
	if !strings.Contains(notice.String(), "Open this link:\n  https://signer.example/approve?id=1\n") {
		t.Fatalf("approval link not relayed: %q", notice.String())
	}
	// The log keeps the daemon's output but never the setup token.
	d.Stop()
	logged, err := os.ReadFile(onboardLogPath(filepath.Join(dir, "bootstrap.json")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), firstRunGatewayMarker) || strings.Contains(string(logged), firstRunTokenMarker) {
		t.Fatalf("onboarding log = %q", logged)
	}
}

func TestPromptPrepareSkipsCapabilityAdvertOnBlankEndpoint(t *testing.T) {
	p, out := testPrompter(strings.Join([]string{"wss://r1", "", "", "openai", "k", "", "gpt-4.1", ""}, "\n") + "\n")
	req, err := promptPrepare(p, "tok", "/work")
	if err != nil {
		t.Fatalf("promptPrepare: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "A model is required") {
		t.Fatalf("blank model was not re-prompted:\n%s", out)
	}
	if model := req["providers"].(map[string]any)["openai"].(map[string]any)["model"]; model != "gpt-4.1" {
		t.Fatalf("model = %v", model)
	}
	if _, ok := req["capability_advert"]; ok {
		t.Fatalf("blank endpoint must not send an advert: %v", req)
	}
	if strings.Contains(out.String(), "Signal relays") {
		t.Fatalf("blank endpoint must not ask NAT follow-ups:\n%s", out)
	}
}
