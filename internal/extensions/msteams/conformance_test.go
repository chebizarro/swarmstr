package msteams

import (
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
	token := ct.Request{Method: "POST", Path: "/botframework.com/oauth2/v2.0/token", Response: `{"access_token":"fixture"}`}
	activity := ct.Request{Method: "POST", Path: "/v3/conversations/conv1/activities", Response: `{"id":"delivered"}`}
	send, react, unreact := activity, activity, activity
	send.BodyContains = ct.Text
	react.BodyContains = `"reactionsAdded":[{"type":"like"}]`
	unreact.BodyContains = `"reactionsRemoved":[{"type":"like"}]`
	ct.Run(t, ct.Fixture{
		Reaction: "like",
		Plugin:   &MSTeamsPlugin{}, Webhook: HandleWebhook,
		Config:       map[string]any{"app_id": "app1", "app_secret": "fixture"},
		Capabilities: sdk.ChannelCapabilities{Typing: true, Reactions: true, Threads: true, Edit: true, Media: true, DirectTextMedia: true},
		Install: func(c *http.Client) func(sdk.ChannelHandle) {
			return func(h sdk.ChannelHandle) {
				b := h.(*teamsBot)
				b.httpClient = c
				b.jwksKeys = map[string]*rsa.PublicKey{testJWTKID: &testJWTKey.PublicKey}
				b.jwksExpires = time.Now().Add(time.Hour)
			}
		},
		Inbound: func(bool) *http.Request {
			body, err := json.Marshal(makeActivity("u1", "<b>hello</b>"))
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/msteams", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer "+makeTestJWT("app1", "https://api.botframework.com", time.Now().Add(time.Hour), time.Now().Add(-time.Minute)))
			return req
		},
		Typing:     []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: `"type":"typing"`, Response: activity.Response}},
		Thread:     []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: `"replyToId":"act1"`, Response: activity.Response}},
		ImageMedia: true,
		Media:      []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: "data:image/png;base64,iVBOR", Response: activity.Response}},
		Want:       sdk.InboundChannelMessage{SenderID: "u1", Text: "hello", EventID: "act1"},
		Send:       []ct.Request{token, send},
		Edit:       []ct.Request{token, {Method: "PUT", Path: "/v3/conversations/conv1/activities/act1", BodyContains: ct.Edit}},
		React:      []ct.Request{token, react},
		Unreact:    []ct.Request{token, unreact},
	})
}
