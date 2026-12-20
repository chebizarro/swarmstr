package googlechat

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := json.Marshal(generateTestSA(t))
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{jwkForPublicKey("fixture", &key.PublicKey)}})
	if err != nil {
		t.Fatal(err)
	}
	bearer := signInboundJWT(t, key, "fixture", "1234567890", googleChatJWTIssuer, time.Now().Add(time.Hour))
	ct.Run(t, ct.Fixture{
		Plugin: &GoogleChatPlugin{}, Webhook: HandleWebhook,
		Config:       map[string]any{"space_name": "spaces/TEST", "service_account_json": string(sa), "project_number": "1234567890"},
		Capabilities: sdk.ChannelCapabilities{Threads: true, MultiAccount: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) {
				b := h.(*gchatBot)
				b.httpClient = c
				b.inboundJWKSURL = "https://jwt.test/jwks"
				b.cachedToken = "fixture"
				b.tokenExpiry = time.Now().Add(time.Hour)
			}
		},
		Inbound: func(bool) *http.Request {
			event := makeMessageEvent("alice@example.test", " hello ")
			event.Message.Thread = &struct {
				Name string `json:"name"`
			}{Name: "spaces/TEST/threads/t1"}
			body, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/googlechat", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer "+bearer)
			return req
		},
		Thread:          []ct.Request{{Method: "POST", Path: "/v1/spaces/TEST/messages", BodyContains: `"thread":{"name":"spaces/TEST/threads/t1"}`, Response: `{}`}},
		Want:            sdk.InboundChannelMessage{SenderID: "alice@example.test", Text: "hello", EventID: "spaces/TEST/messages/m1", ThreadID: "spaces/TEST/threads/t1"},
		InboundRequests: []ct.Request{{Method: "GET", Path: "/jwks", Response: string(jwks)}},
		Send:            []ct.Request{{Method: "POST", Path: "/v1/spaces/TEST/messages", BodyContains: ct.Text, Response: `{}`}},
	})
}
