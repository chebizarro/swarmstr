package msteams

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ct "metiq/internal/extensions/conformtest"
	"metiq/internal/gateway/channels"
	"metiq/internal/plugins/sdk"
)

func TestChannelConformance(t *testing.T) {
	for _, kind := range []string{"inline-image", "sharepoint-file", "connector-file"} {
		t.Run(kind, func(t *testing.T) { testChannelConformance(t, kind) })
	}
}

func testChannelConformance(t *testing.T, kind string) {
	const connector = "https://smba.trafficmanager.net/amer/v3/attachments/img/views/original"
	const sharePoint = "https://tenant-my.sharepoint.com/download?tempauth=fixture"
	attachment, host, auth := connector, "smba.trafficmanager.net", "Bearer fixture"
	attachmentRequests := []ct.Request{{Method: "POST", Path: "/botframework.com/oauth2/v2.0/token", Response: `{"access_token":"fixture"}`}}
	want := sdk.InboundChannelMessage{SenderID: "u1", Text: "hello", EventID: "act1", MediaURL: connector, MediaMIME: "image/png",
		Attachments: []sdk.InboundAttachment{{Name: "test.png", MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\n")}}}
	att := teamsAttachment{ContentType: "image/png", ContentURL: connector, Name: "test.png"}
	if kind != "inline-image" {
		att = teamsAttachment{ContentType: fileDownloadInfo, ContentURL: connector, Name: "test.pdf"}
		want.MediaURL, want.MediaMIME = "", ""
		want.Attachments = []sdk.InboundAttachment{{Name: "test.pdf", MIME: "application/pdf", Data: []byte("%PDF-fixture")}}
		if kind == "sharepoint-file" {
			att.Content = json.RawMessage(`{"downloadUrl":"` + sharePoint + `"}`)
			attachment, host, auth = sharePoint, "tenant-my.sharepoint.com", ""
			attachmentRequests = nil
		}
	}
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
				b.uploadDo = c.Do
				b.mediaFetch = func(_ context.Context, ref string, headers map[string]string, opts channels.SafeHTTPOptions) (channels.MediaBlob, error) {
					if ref != attachment || headers["Authorization"] != auth || len(opts.AllowedHosts) != 1 || opts.AllowedHosts[0] != host || opts.MaxBytes != channels.DefaultMaxMediaBytes {
						return channels.MediaBlob{}, fmt.Errorf("wrong authenticated media fetch policy")
					}
					return channels.MediaBlob{MIME: want.Attachments[0].MIME, Data: want.Attachments[0].Data}, nil
				}
				b.jwksKeys = map[string]*rsa.PublicKey{testJWTKID: &testJWTKey.PublicKey}
				b.jwksExpires = time.Now().Add(time.Hour)
			}
		},
		Inbound: func(bool) *http.Request {
			in := makeActivity("u1", "<b>hello</b>")
			in.Conversation = json.RawMessage(`{"id":"conv1","conversationType":"personal"}`)
			in.Attachments = []teamsAttachment{{ContentType: "text/html", Content: json.RawMessage(`"<img>"`)}, att}
			return conformanceActivity(t, in)
		},
		FollowUp: func(ctx context.Context, h sdk.ChannelHandle, step func([]ct.Request, func())) {
			if kind == "sharepoint-file" {
				testFileConsentFlow(t, ctx, h, step, token, activity)
			}
		},
		Typing:             []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: `"type":"typing"`, Response: activity.Response}},
		Thread:             []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: `"replyToId":"act1"`, Response: activity.Response}},
		ImageMedia:         true,
		Media:              []ct.Request{token, {Method: "POST", Path: activity.Path, BodyContains: "data:image/png;base64,iVBOR", Response: activity.Response}},
		AttachmentRequests: attachmentRequests,
		Want:               want,
		Send:               []ct.Request{token, send},
		Edit:               []ct.Request{token, {Method: "PUT", Path: "/v3/conversations/conv1/activities/act1", BodyContains: ct.Edit}},
		React:              []ct.Request{token, react},
		Unreact:            []ct.Request{token, unreact},
	})
}

func conformanceActivity(t *testing.T, activity botFrameworkActivity) *http.Request {
	t.Helper()
	body, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/msteams", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+makeTestJWT("app1", "https://api.botframework.com", time.Now().Add(time.Hour), time.Now().Add(-time.Minute)))
	return req
}

func testFileConsentFlow(t *testing.T, ctx context.Context, h sdk.ChannelHandle, step func([]ct.Request, func()), token, activity ct.Request) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "report.txt")
	const data = "fixture document"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var id string
	consent := activity
	consent.BodyContains = fileConsentCard
	consent.Check = func(_ *http.Request, body []byte) {
		var card struct {
			Attachments []struct {
				Name    string
				Content struct {
					SizeInBytes                   int
					AcceptContext, DeclineContext struct{ ID string }
				}
			}
		}
		if err := json.Unmarshal(body, &card); err != nil || len(card.Attachments) != 1 {
			t.Fatalf("invalid consent card: %s (%v)", body, err)
		}
		got := card.Attachments[0]
		id = got.Content.AcceptContext.ID
		if id == "" || got.Content.DeclineContext.ID != id || got.Name != "report.txt" || got.Content.SizeInBytes != len(data) {
			t.Fatalf("invalid consent context: %s", body)
		}
	}
	send := func() {
		step([]ct.Request{token, consent}, func() {
			if err := h.(sdk.MediaHandle).SendMedia(ctx, sdk.DirectTextMediaPayload{To: "u1", Media: []sdk.MediaPayloadInput{{Path: path}}}); err != nil {
				t.Fatal(err)
			}
		})
	}
	invoke := func(sender, action, uploadURL string, status int, requests ...ct.Request) {
		step(requests, func() {
			in := makeActivity(sender, "")
			in.Type, in.Name = "invoke", "fileConsent/invoke"
			in.Value = json.RawMessage(fmt.Sprintf(`{"action":%q,"context":{"id":%q},"uploadInfo":{"uploadUrl":%q,"contentUrl":"https://tenant-my.sharepoint.com/report.txt","uniqueId":"item-1","fileType":"txt"}}`, action, id, uploadURL))
			w := httptest.NewRecorder()
			HandleWebhook(ct.ChannelID, w, conformanceActivity(t, in))
			if w.Code != status {
				t.Fatalf("invoke status = %d, want %d", w.Code, status)
			}
		})
	}
	const uploadURL = "https://tenant-my.sharepoint.com/upload?tempauth=fixture"
	upload := ct.Request{Method: "PUT", Path: "/upload", BodyContains: data, Check: func(req *http.Request, body []byte) {
		if string(body) != data || req.URL.String() != uploadURL || req.ContentLength != int64(len(data)) ||
			req.Header.Get("Content-Range") != "bytes 0-15/16" || req.Header.Get("Authorization") != "" {
			t.Error("incorrect upload request")
		}
	}}
	info := activity
	info.BodyContains = fileInfoCard
	info.Check = func(_ *http.Request, body []byte) {
		for _, part := range []string{`"uniqueId":"item-1"`, `"fileType":"txt"`, `"contentUrl":"https://tenant-my.sharepoint.com/report.txt"`} {
			if !strings.Contains(string(body), part) {
				t.Errorf("file info card missing %s", part)
			}
		}
	}
	send() // Only the consent card is sent initially.
	invoke("other-user", "accept", uploadURL, http.StatusOK)
	invoke("u1", "accept", "https://tenant.sharepoint.com.invalid/upload", http.StatusBadRequest)
	invoke("u1", "accept", uploadURL, http.StatusOK, upload, token, info)
	invoke("u1", "accept", uploadURL, http.StatusOK)
	send()
	invoke("u1", "decline", "", http.StatusOK)
	invoke("u1", "accept", uploadURL, http.StatusOK)
}
