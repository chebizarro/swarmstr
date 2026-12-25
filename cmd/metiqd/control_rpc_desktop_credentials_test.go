package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"golang.org/x/oauth2"

	"metiq/internal/agent"
	"metiq/internal/config"
	"metiq/internal/gateway/channels"
	"metiq/internal/gateway/methods"
	"metiq/internal/mcp"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/secrets"
	"metiq/internal/store/state"
)

func TestDesktopCredentialAssociationFailureIsObservableAndCleanable(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	vault := secrets.NewStore([]string{path + ".unused-env"})
	vault.SetBackend(&gatewayProtectedBackend{})
	h.deps.services = &daemonServices{handlers: handlerServices{secretsStore: vault}}
	const canary = "credential-canary-must-stay-in-vault"
	writeSecret := func() {
		res, err := secretsStoreCall(t, h, methods.MethodSecretsStoreSet, `{"name":"NEW_TOKEN","kind":"secret","value":`+fmt.Sprintf("%q", canary)+`}`, true)
		if err != nil {
			t.Fatal(err)
		}
		assertNoCredential(t, res.Result, canary)
	}
	attach := func(kind, target string) (nostruntime.ControlRPCResult, error) {
		return h.Handle(context.Background(), nostruntime.ControlRPCInbound{
			Method: methods.MethodConfigDesktopSetCredential, Internal: true,
			Params: json.RawMessage(fmt.Sprintf(`{"baseHash":%q,"kind":%q,"target":%q,"secretName":"NEW_TOKEN","restart":"defer"}`, h.deps.configState.Get().Hash(), kind, target)),
		})
	}
	writeSecret()
	initial := h.deps.configState.Get()
	authority := h.deps.configState.authority
	write := authority.write
	authority.write = func(string, state.ConfigDoc, config.Projection) error { return errors.New("config file write failed") }
	if _, err := attach("provider", "openai"); err == nil || strings.Contains(err.Error(), canary) {
		t.Fatal("unsanitized or missing commit failure")
	}
	if h.deps.configState.Get().Hash() != initial.Hash() || readConfigFileDoc(t, path).Hash() != initial.Hash() {
		t.Fatal("failed association changed config")
	}
	list, err := secretsStoreCall(t, h, methods.MethodSecretsStoreList, `{}`, true)
	if err != nil {
		t.Fatal(err)
	}
	raw := assertNoCredential(t, list.Result, canary)
	if !strings.Contains(string(raw), `"name":"NEW_TOKEN"`) {
		t.Fatal("unassociated entry absent from list")
	}
	if _, err := secretsStoreCall(t, h, methods.MethodSecretsStoreDelete, `{"name":"NEW_TOKEN"}`, true); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.ResolveStoredCredential("NEW_TOKEN"); err == nil {
		t.Fatal("cleanup left credential available")
	}
	authority.write = write
	if _, err := attach("provider", "openai"); err == nil {
		t.Fatal("associated a missing credential")
	}
	writeSecret()
	res, err := attach("provider", "openai")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Result.(methods.ConfigDesktopPatchResult).RestartPending {
		t.Fatal("provider association should report restart pending")
	}
	assertNoCredential(t, res.Result, canary)
	doc := h.deps.configState.Get()
	if initial.Providers["openai"].APIKey == doc.Providers["openai"].APIKey || doc.Providers["openai"].APIKey != "stored:NEW_TOKEN" {
		t.Fatal("expected reference-only change")
	}
	file, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(file), canary) {
		t.Fatal("credential persisted outside protected store")
	}
	read, err := h.Handle(context.Background(), nostruntime.ControlRPCInbound{Method: methods.MethodConfigDesktopGet, Internal: true})
	if err != nil {
		t.Fatal(err)
	}
	if raw := assertNoCredential(t, read.Result, canary); strings.Contains(string(raw), "NEW_TOKEN") {
		t.Fatal("typed config exposed credential reference")
	}
	prior := providerCredentialStore.Swap(vault)
	t.Cleanup(func() { providerCredentialStore.Store(prior) })
	provider, err := buildProviderForAgentModel(doc, state.AgentConfig{}, "gpt-4o")
	if err != nil {
		t.Fatal(err)
	}
	p, ok := provider.(*agent.OpenAIChatProvider)
	if !ok || p.APIKey != canary {
		t.Fatal("provider did not receive resolved credential")
	}
	if value, _ := vault.Resolve("stored:NEW_TOKEN"); value == canary {
		t.Fatal("generic resolver exposed protected credential")
	}
	if _, err := secretsStoreCall(t, h, methods.MethodSecretsStoreDelete, `{"name":"NEW_TOKEN"}`, true); err != nil {
		t.Fatal(err)
	}
	if _, err := buildProviderForAgentModel(doc, state.AgentConfig{}, "gpt-4o"); err == nil {
		t.Fatal("missing protected reference fell back to ambient credentials")
	}
}

func TestDesktopCredentialChannelAndMCPReferences(t *testing.T) {
	ctx := context.Background()
	vault := secrets.NewStore([]string{""})
	vault.SetBackend(&gatewayProtectedBackend{})
	const canary = "channel-and-mcp-fixture-token"
	if _, err := vault.SetStoredSecret("BOT_SECRET", canary, secrets.StoredSecretKindSecret, nil, "fixture"); err != nil {
		t.Fatal(err)
	}
	var initial state.ConfigDoc
	if err := json.Unmarshal([]byte(`{
  "nostr_channels":{"work":{"kind":"slack","config":{"channel_id":"C1"}}},
	"extra":{"mcp":{"enabled":true,"servers":{"example":{"enabled":true,"type":"http","url":"https://example.invalid/mcp","oauth":{"enabled":true,"client_id":"fixture","authorize_url":"https://example.invalid/authorize","token_url":"https://example.invalid/token"}}}}}
 }`), &initial); err != nil {
		t.Fatal(err)
	}
	doc, err := methods.AssociateDesktopCredential(initial, methods.DesktopSetCredentialRequest{Kind: "channel", Target: "work", SecretName: "BOT_SECRET"})
	if err != nil {
		t.Fatal(err)
	}
	if initial.NostrChannels["work"].Config["bot_token"] != nil {
		t.Fatal("channel mutation aliased baseline")
	}
	doc, err = methods.AssociateDesktopCredential(doc, methods.DesktopSetCredentialRequest{Kind: "mcp", Target: "example", SecretName: "BOT_SECRET"})
	if err != nil {
		t.Fatal(err)
	}
	assertNoCredential(t, doc, canary)
	if raw := assertNoCredential(t, initial, canary); strings.Contains(string(raw), "BOT_SECRET") {
		t.Fatal("MCP mutation aliased baseline")
	}
	channels.ConfigureChannelAccounts(doc.NostrChannels)
	t.Cleanup(func() { channels.ConfigureChannelAccounts(nil) })
	params, err := channels.ResolveChannelAccountParams(ctx, vault, "slack", map[string]any{"account_id": "work"})
	if err != nil || params["bot_token"] != canary || params["channel_id"] != "C1" {
		t.Fatal("channel adapter boundary did not resolve stored reference")
	}
	server := mcp.ResolveConfigDoc(doc).Servers["example"].ServerConfig
	ctl := &mcpAuthController{secrets: vault}
	if got, err := ctl.resolveClientSecret(server, "old-override"); err != nil || got != canary {
		t.Fatal("MCP OAuth did not resolve configured protected reference")
	}
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_secret") != canary {
			t.Error("OAuth refresh did not send the stored client credential")
		}
		http.Error(w, canary, http.StatusUnauthorized)
	}))
	defer issuer.Close()
	server.OAuth.TokenURL = issuer.URL
	if _, err := ctl.exchangeRefreshToken(ctx, server, &oauth2.Token{RefreshToken: "fixture-refresh"}); err == nil || strings.Contains(err.Error(), canary) {
		t.Fatal("OAuth refresh should report the rejection without the echoed credential")
	}
	if _, err := vault.DeleteStoredSecret("BOT_SECRET"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.resolveClientSecret(server, "old-override"); err == nil {
		t.Fatal("MCP used fallback after credential deletion")
	}
}

func assertNoCredential(t *testing.T, v any, canary string) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil || strings.Contains(string(raw), canary) {
		t.Fatal("unsafe credential projection")
	}
	return raw
}
