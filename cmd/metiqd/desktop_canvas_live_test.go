package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/pkg/metiqclient"
)

func verifyDesktopCanvas(ctx context.Context, t *testing.T, issuer, reader *metiqclient.Client, origin, workspace string) {
	t.Helper()
	if expected := os.Getenv("METIQ_W97_EXPECT_BUILD"); expected != "" && reader.Features().ServerVersion != expected {
		t.Fatalf("daemon build = %q, expected %q", reader.Features().ServerVersion, expected)
	}
	call := func(client *metiqclient.Client, method, args string, result any) {
		t.Helper()
		reply, err := client.Call(ctx, method, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if result != nil {
			if err := json.Unmarshal(reply, result); err != nil {
				t.Fatalf("%s reply: %v", method, err)
			}
		}
	}
	const canvasID = "w97-canvas"
	const session = "w97-session"
	const html = "<p>Preview fixture</p>"
	observe, err := reader.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"canvas.update", "canvas.deleted"}})
	if err != nil {
		t.Fatal(err)
	}
	defer observe.Close()
	push := func(name string) {
		t.Helper()
		select {
		case event, ok := <-observe.Events:
			if !ok || event.Name != name {
				t.Fatalf("expected %s, received %s", name, event.Name)
			}
		case <-ctx.Done():
			t.Fatalf("no %s from live daemon: %v", name, ctx.Err())
		}
	}
	call(issuer, "sessions.create", `{"key":"w97-session","label":"Preview fixture"}`, nil)
	call(issuer, "canvas.update", `{"id":"w97-canvas","content_type":"html","data":"<p>Preview fixture</p>"}`, nil)
	push("canvas.update")
	var list struct{ Canvases []struct{ ID string } }
	call(reader, "canvas.list", `{}`, &list)
	if len(list.Canvases) != 1 || list.Canvases[0].ID != canvasID {
		t.Fatalf("canvas list: %+v", list)
	}
	var doc struct {
		Canvas struct {
			ID, Data    string
			ContentType string `json:"content_type"`
		}
	}
	call(reader, "canvas.get", `{"id":"w97-canvas"}`, &doc)
	if doc.Canvas.ID != canvasID || doc.Canvas.Data != html || doc.Canvas.ContentType != "html" {
		t.Fatalf("canvas read: %+v", doc)
	}
	call(issuer, "board.widget.put", `{"sessionKey":"w97-session","name":"canvas","content":{"kind":"canvas-doc","docId":"w97-canvas"}}`, nil)
	call(issuer, "board.widget.put", `{"sessionKey":"w97-session","name":"widget","content":{"kind":"html","html":"<p>Preview fixture</p>"}}`, nil)
	var board struct {
		Widgets []struct{ Name, CanvasDocID, FrameURL, ViewTicket string }
	}
	call(reader, "board.get", `{"sessionKey":"w97-session"}`, &board)
	if len(board.Widgets) != 2 {
		t.Fatalf("expected two widgets; got %d", len(board.Widgets))
	}
	for _, widget := range board.Widgets {
		switch widget.Name {
		case "canvas":
			if widget.CanvasDocID != canvasID || widget.ViewTicket != "" {
				t.Fatal("canvas reference missing or incorrectly ticketed")
			}
		case "widget":
			if widget.ViewTicket == "" || !strings.HasPrefix(widget.FrameURL, "/__metiq__/board/") {
				t.Fatal("ticketed frame URL missing")
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+widget.FrameURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			bytes, err := io.ReadAll(io.LimitReader(response.Body, 1024))
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || string(bytes) != html ||
				!strings.Contains(response.Header.Get("Content-Security-Policy"), "sandbox allow-scripts") {
				t.Fatalf("ticketed board frame: status %d, read error %v", response.StatusCode, err)
			}
			ticket, err := json.Marshal(widget.ViewTicket)
			if err != nil {
				t.Fatal(err)
			}
			call(issuer, "board.prompt.authorize", `{"ticket":`+string(ticket)+`}`, nil)
		default:
			t.Fatalf("unexpected widget %q", widget.Name)
		}
	}
	call(issuer, "canvas.delete", `{"id":"w97-canvas"}`, nil)
	push("canvas.deleted")
	call(reader, "canvas.list", `{}`, &list)
	if len(list.Canvases) != 0 {
		t.Fatal("deleted canvas still listed")
	}

	if err := os.WriteFile(filepath.Join(workspace, "w97-preview.html"), []byte(html), 0600); err != nil {
		t.Fatal(err)
	}
	var preview struct{ HTML, PreviewID, Status string }
	call(reader, "sessions.files.preview", `{"sessionKey":"w97-session","path":"w97-preview.html","html":"<p onclick='fixture()'>Preview fixture</p>"}`, &preview)
	if preview.Status != "ready" || preview.PreviewID == "" || !strings.Contains(preview.HTML, html) || strings.Contains(preview.HTML, "onclick") {
		t.Fatal("invalid static HTML preview")
	}
	var release struct{ Released bool }
	args, err := json.Marshal(map[string]string{"sessionKey": session, "path": "w97-preview.html", "previewId": preview.PreviewID})
	if err != nil {
		t.Fatal(err)
	}
	call(reader, "sessions.files.preview.release", string(args), &release)
	if !release.Released {
		t.Fatal("preview lease not released")
	}
	t.Log("W9.7 live: canvas invalidations and reads, board canvas reference and credential-free ticketed frame, session HTML preview and lease release")
}
