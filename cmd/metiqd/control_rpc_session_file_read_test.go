package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestSessionFileTransportFencesAndRelease(t *testing.T) {
	base := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("METIQ_WORKSPACE", root)
	if err := os.WriteFile(filepath.Join(root, "page.html"), []byte("download fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	backing := newTestStore()
	docs, tx := state.NewDocsRepository(backing, "fixture"), state.NewTranscriptRepository(backing, "fixture")
	sessions, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docs.PutSession(base, "file-session", state.SessionDoc{SessionID: "file-session"}); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Put("file-session", state.SessionEntry{SessionID: "physical"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.PutEntry(base, state.TranscriptEntryDoc{SessionID: "physical", EntryID: "receipt", Role: "system", Text: "native read receipt", FileWorkspaceRoot: root, FileWorkspaceName: "page.html"}); err != nil {
		t.Fatal(err)
	}
	cfg := minimalOpenCfg()
	owner := sessioncoord.New(docs, sessions)
	if _, err := owner.AssignOwner(base, "file-session", "human", "alice", sessioncoord.Actor{Admin: true}); err != nil {
		t.Fatal(err)
	}
	h := newControlRPCHandler(controlRPCDeps{sessionCoordinator: owner, sessionStore: sessions, docsRepo: docs, transcriptRepo: tx, configState: newRuntimeConfigStore(cfg)})
	ctx := gatewayws.ContextWithControlPrincipal(base, gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", Subject: "bob", ScopesEnforced: true})
	conn := "files:" + t.Name()
	t.Cleanup(func() { sessionFileGrants.Drop(conn) })
	ctx = gatewayws.ContextWithConnectionID(ctx, conn)
	call := func(method, params string) (map[string]any, error) {
		r, err := h.handleSessionFileRead(ctx, nostruntime.ControlRPCInbound{Params: json.RawMessage(params)}, method, cfg)
		if err != nil {
			return nil, err
		}
		return r.Result.(map[string]any), nil
	}
	redeem := func(url string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		sessionFileGrants.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil))
		return rr
	}
	valid := `{"sessionKey":"file-session","path":"page.html","messageEntryId":"receipt"}`
	if _, err := call(methods.MethodSessionsFilesDownload, strings.ReplaceAll(valid, "receipt", "absent")); err == nil {
		t.Fatal("unknown history fell back to live root")
	}
	if _, err := call(methods.MethodSessionsFilesDownload, `{"sessionKey":"file-session","path":"outside/file"}`); err == nil {
		t.Fatal("symlink escape accepted")
	}
	out, err := call(methods.MethodSessionsFilesDownload, valid)
	if err != nil {
		t.Fatal(err)
	}
	ticket := out["url"].(string)
	if rr := redeem(ticket); rr.Code != 200 || rr.Body.String() != "download fixture" || !strings.Contains(rr.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("download: %d %s", rr.Code, rr.Body.String())
	}
	if rr := redeem(ticket); rr.Code != 404 {
		t.Fatal("download ticket replay accepted")
	}
	out, err = call(methods.MethodSessionsFilesDownload, valid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.SetVisibility(base, "file-session", "draft", sessioncoord.Actor{Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	if rr := redeem(out["url"].(string)); rr.Code != 404 {
		t.Fatal("read after visibility revocation")
	}
	if _, err := owner.SetVisibility(base, "file-session", "shared", sessioncoord.Actor{Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	previewParams := strings.TrimSuffix(valid, "}") + `,"html":"<p onclick='bad()'>safe</p>"}`
	out, err = call(methods.MethodSessionsFilesPreview, previewParams)
	if err != nil || out["status"] != "ready" {
		t.Fatalf("preview %v %v", out, err)
	}
	preview := out["sandboxPath"].(string)
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_PHASE9_PREVIEW_CAPTURE"), strings.NewReplacer(preview, "/fixture/preview", out["previewId"].(string), "preview_fixture"))
	if capture != nil {
		capture.record(methods.MethodSessionsFilesPreview, json.RawMessage(previewParams), setupParams(t, out), nil)
	}
	if rr := redeem(preview); rr.Code != 200 || strings.Contains(rr.Body.String(), "onclick") || !strings.Contains(rr.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	release := strings.TrimSuffix(valid, "}") + `,"previewId":"` + out["previewId"].(string) + `"}`
	if r, err := call(methods.MethodSessionsFilesPreviewRelease, strings.Replace(release, "page.html", "other.html", 1)); err != nil || r["released"] != false {
		t.Fatalf("cross-binding release: %v %v", r, err)
	}
	if r, err := call(methods.MethodSessionsFilesPreviewRelease, release); err != nil || r["released"] != true {
		t.Fatalf("release: %v %v", r, err)
	} else if capture != nil {
		capture.record(methods.MethodSessionsFilesPreviewRelease, json.RawMessage(release), setupParams(t, r), nil)
	}
	if rr := redeem(preview); rr.Code != 404 {
		t.Fatal("released preview was served")
	}
}
