package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDocumentedProviderRouteContracts(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "must-not-cross-route")
	t.Setenv("OPENAI_ORG_ID", "unrelated-org")
	t.Setenv("OPENAI_PROJECT_ID", "unrelated-project")
	t.Setenv("CLOUDFLARE_AI_GATEWAY_ID", "fixture-gateway")
	registry := DefaultProviderRegistry()
	for _, route := range documentedChatRoutes {
		t.Run(route.id, func(t *testing.T) {
			desc, ok := registry.Descriptor(route.id)
			if !ok || len(desc.Aliases) != 0 || len(desc.Prefixes) != 1 || desc.Prefixes[0] != route.id+"/" {
				t.Fatal("unexpected route selection surface")
			}
			if _, ok := registry.Match(route.id); ok {
				t.Fatal("bare provider selected as a model")
			}
			t.Setenv(route.keyEnv, "")
			t.Setenv(route.baseEnv, "")
			model := "SomeVendor/CaseSensitiveModel"
			ref := route.id + "/" + model
			if route.id == "kimi-coding" {
				ref = "Kimi-coding/" + model
			} // folding must not truncate wire ID bytes
			key := "fake-route-key"
			if strings.HasPrefix(route.base, "http://") {
				key = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/fixture/v1/chat/completions" {
					t.Errorf("unexpected route: %s %s", r.Method, r.URL.Path)
				}
				var wire struct {
					Model     string
					Stream    bool
					MaxTokens int `json:"max_tokens"`
				}
				if json.NewDecoder(r.Body).Decode(&wire) != nil || wire.Model != model {
					t.Error("wire model did not preserve provider model ID")
				}
				if route.id == "novita" && wire.MaxTokens != 64 {
					t.Error("Novita request missing required max_tokens")
				}
				wantBearer, wantAPIKey := "", ""
				if key != "" {
					if route.id == "microsoft-foundry" || route.id == "xiaomi" {
						wantAPIKey = key
					} else {
						wantBearer = "Bearer " + key
					}
				}
				if r.Header.Get("Authorization") != wantBearer || r.Header.Get("api-key") != wantAPIKey {
					t.Error("wrong route auth header")
				}
				if r.Header.Get("OpenAI-Organization") != "" || r.Header.Get("OpenAI-Project") != "" {
					t.Error("ambient OpenAI headers escaped route")
				}
				if route.id == "cloudflare-ai-gateway" && r.Header.Get("cf-aig-gateway-id") != "fixture-gateway" {
					t.Error("missing gateway ID")
				}
				if wire.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
			}))
			defer srv.Close()
			base := srv.URL + "/fixture/v1"
			p, err := BuildProviderWithOverride(ref, ProviderOverride{APIKey: key, BaseURL: base})
			if err != nil {
				t.Fatal(err)
			}
			res, err := p.Generate(context.Background(), Turn{UserText: "test", MaxOutputTokens: 64})
			if err != nil || res.Text != "OK" {
				t.Fatalf("route generation failed: %v", err)
			}
			cp, err := BuildChatProviderForModel(ref, key, base, nil)
			if err != nil {
				t.Fatal(err)
			}
			var streamed strings.Builder
			_, err = cp.(StreamingChatProvider).ChatStream(context.Background(), []LLMMessage{{Role: "user", Content: "test"}}, nil, ChatOptions{MaxTokens: 64}, func(s string) { streamed.WriteString(s) })
			if err != nil || streamed.String() != "OK" {
				t.Fatalf("route streaming failed: %v", err)
			}
			if _, err := desc.Factory(route.id+"/", ProviderOverride{APIKey: key, BaseURL: base}); err == nil {
				t.Fatal("empty wire model accepted")
			}
			if _, err := desc.Factory(ref, ProviderOverride{APIKey: "key", BaseURL: "https://user:pass@example.com/v1"}); err == nil {
				t.Fatal("URL with userinfo accepted")
			}
			if route.base == "" {
				if _, err := desc.Factory(ref, ProviderOverride{APIKey: "key"}); err == nil {
					t.Fatal("missing deployment endpoint accepted")
				}
			}
		})
	}
	if _, ok := registry.Descriptor("deepinfra"); !ok {
		t.Fatal("existing DeepInfra route was removed")
	}
}

func TestDocumentedProviderRouteDoesNotFollowRedirect(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { leaked.Store(true); w.WriteHeader(http.StatusForbidden) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	const model = "microsoft-foundry/deployment"
	p, err := BuildProviderWithOverride(model, ProviderOverride{APIKey: "fixture-key", BaseURL: origin.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Generate(context.Background(), Turn{UserText: "test"}); err == nil {
		t.Fatal("redirect treated as success")
	}
	cp, err := BuildChatProviderForModel(model, "fixture-key", origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cp.Chat(context.Background(), []LLMMessage{{Role: "user", Content: "test"}}, nil, ChatOptions{}); err == nil {
		t.Fatal("fallback-chat redirect treated as success")
	}
	if leaked.Load() {
		t.Fatal("provider redirect crossed the configured endpoint")
	}
}

// TestLiveDocumentedProviderRoutes is billed inference when explicitly enabled.
// Require route-specific credentials AND a model so having a key in the shell
// never accidentally runs a provider during ordinary tests.
func TestLiveDocumentedProviderRoutes(t *testing.T) {
	for _, route := range documentedChatRoutes {
		t.Run(route.id, func(t *testing.T) {
			if os.Getenv("METIQ_LIVE_PROVIDER_ROUTES") != "1" {
				t.Skip("set METIQ_LIVE_PROVIDER_ROUTES=1 to enable live inference")
			}
			modelEnv := "METIQ_LIVE_" + strings.ToUpper(strings.ReplaceAll(route.id, "-", "_")) + "_MODEL"
			model := strings.TrimSpace(os.Getenv(modelEnv))
			if strings.TrimSpace(os.Getenv(route.keyEnv)) == "" || model == "" {
				t.Skipf("requires %s and %s", route.keyEnv, modelEnv)
			}
			if route.base == "" && strings.TrimSpace(os.Getenv(route.baseEnv)) == "" {
				t.Skipf("requires %s", route.baseEnv)
			}
			if route.id == "cloudflare-ai-gateway" && strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_GATEWAY_ID")) == "" {
				t.Skip("requires CLOUDFLARE_AI_GATEWAY_ID")
			}
			p, err := NewProviderForModel(route.id + "/" + model)
			if err != nil {
				t.Fatalf("route setup failed: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			turn := Turn{UserText: "Reply with just the word OK.", MaxOutputTokens: 256}
			var streamed strings.Builder
			result, err := p.(StreamingAgenticProvider).GenerateStreaming(ctx, turn, func(s string) { streamed.WriteString(s) })
			if err != nil {
				t.Fatalf("live inference failed (%T)", err)
			}
			if strings.TrimSpace(result.Text) == "" || strings.TrimSpace(streamed.String()) == "" {
				t.Fatal("live inference returned no text")
			}
		})
	}
}
