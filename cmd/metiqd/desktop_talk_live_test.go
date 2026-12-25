package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"metiq/pkg/metiqclient"
)

func desktopTalkProvider(t *testing.T) (string, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/speech" {
			if r.Header.Get("Authorization") != "Bearer local-loopback-test" || r.Method != http.MethodPost {
				http.Error(w, "invalid speech request", http.StatusUnauthorized)
				return
			}
			var req struct{ Voice string }
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Voice != "nova" {
				http.Error(w, "typed voice did not reach speech provider", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("fixture-bytes"))
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req struct{ Type, Audio string }
			if conn.ReadJSON(&req) != nil {
				return
			}
			if req.Type == "input_audio_buffer.append" {
				if conn.WriteJSON(map[string]string{"type": "response.output_audio.delta", "delta": req.Audio}) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), server.URL
}

func verifyDesktopTalk(t *testing.T, ctx context.Context, peer, operator *metiqclient.Client) {
	t.Helper()
	call := func(c *metiqclient.Client, method string, params any, dst any) {
		t.Helper()
		raw, err := c.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if dst != nil && json.Unmarshal(raw, dst) != nil {
			t.Fatalf("%s: invalid reply %s", method, raw)
		}
	}
	sub, err := peer.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"talk.session.audio", "talk.session.closed", "talk.session.transcript"}, BufferSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	var settings struct{ BaseHash string }
	call(operator, "config.desktopGet", map[string]string{}, &settings)
	var patched struct{ OK, RestartPending bool }
	call(operator, "config.desktopPatch", map[string]any{
		"baseHash": settings.BaseHash, "restart": "defer", "changes": []map[string]any{
			{"path": "talk.tts_provider", "value": "openai"},
			{"path": "talk.voice_model", "value": "nova"},
			{"path": "talk.barge_in_sensitivity", "value": 0.75},
		},
	}, &patched)
	if !patched.OK || patched.RestartPending {
		t.Fatalf("Talk defaults did not hot apply: %+v", patched)
	}
	var config struct{ Config struct{ Talk map[string]any } }
	call(peer, "talk.config", map[string]string{}, &config)
	if got := config.Config.Talk["barge_in_sensitivity"]; got != 0.75 {
		t.Fatalf("Talk did not see typed sensitivity: %v", got)
	}
	call(peer, "talk.catalog", map[string]string{}, nil)
	var created struct {
		SessionID               string
		InputAudio, OutputAudio struct {
			Encoding               string
			SampleRateHz, Channels int
		}
	}
	call(peer, "talk.session.create", map[string]string{"mode": "realtime", "provider": "openai-realtime"}, &created)
	if created.SessionID == "" || created.InputAudio.Encoding != "pcm16" || created.InputAudio.SampleRateHz != 24000 ||
		created.InputAudio.Channels != 1 || created.InputAudio != created.OutputAudio {
		t.Fatalf("unexpected audio descriptors: %+v", created)
	}
	ref := map[string]string{"session_id": created.SessionID}
	if _, err := operator.Call(ctx, "talk.session.startTurn", setupParams(t, ref)); err == nil {
		t.Fatal("operator socket accessed talk socket session")
	}
	call(peer, "talk.session.startTurn", ref, nil)
	call(peer, "talk.session.appendAudio", map[string]string{"session_id": created.SessionID, "audioBase64": "AAABAA=="}, nil)
	for {
		select {
		case ev, ok := <-sub.Events:
			if !ok {
				t.Fatal("talk stream closed")
			}
			if ev.Name != "talk.session.audio" {
				continue
			}
			var output struct{ SessionID, AudioBase64, Format string }
			if json.Unmarshal(ev.Payload, &output) != nil || output.SessionID != created.SessionID || output.AudioBase64 != "AAABAA==" || output.Format != "pcm16" {
				t.Fatalf("unexpected audio event: %s", ev.Payload)
			}
		case <-ctx.Done():
			t.Fatal("talk audio not delivered")
		}
		break
	}
	call(peer, "talk.session.endTurn", ref, nil)
	call(peer, "talk.session.cancelOutput", ref, nil)
	call(peer, "talk.session.close", ref, nil)
	var speech struct{ AudioBase64, AudioPath, MimeType string }
	call(peer, "talk.speak", map[string]any{"text": "Fixture", "inlineOnly": true}, &speech)
	if speech.AudioBase64 != "Zml4dHVyZS1ieXRlcw==" || speech.AudioPath != "" || speech.MimeType != "audio/mpeg" {
		t.Fatalf("unexpected inline speech result: %+v", speech)
	}
	if want := "v0.1.0-alpha.11.w911"; peer.Features().ServerVersion != want {
		t.Fatalf("W9.11 hello build %q, want %q", peer.Features().ServerVersion, want)
	}
	t.Log("W9.11: dedicated gateway relay socket, loopback PCM and inline speech verified")
}
