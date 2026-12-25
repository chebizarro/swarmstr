package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"testing"

	"metiq/pkg/metiqclient"
)

func verifyDesktopCapabilities(ctx context.Context, t *testing.T, client *metiqclient.Client, root string) {
	t.Helper()
	workspace := filepath.Join(root, "workspace")
	catalog := os.Getenv("METIQ_W73_CATALOG_LIVE") != ""
	version := "v0.1.0-alpha.11.w73"
	if catalog {
		version = "v0.1.0-alpha.11.w73c1"
	}
	if got := client.Features().ServerVersion; got != version {
		t.Fatalf("W7.3 candidate build: %s", got)
	}
	call := func(method string, params any, key string) json.RawMessage {
		t.Helper()
		reply, err := client.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(reply, &body); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if body[key] == nil || string(body["ok"]) == "false" {
			t.Fatalf("%s: invalid result %s", method, reply)
		}
		t.Logf("W7.3 live: %s", method)
		return body[key]
	}
	empty := map[string]any{}
	const skill = "desktop-fixture"
	var skillRevision string
	call("skills.status", empty, "skills")
	skillResults := call("skills.search", map[string]string{"query": skill}, "results")
	call("skills.detail", map[string]string{"slug": skill}, "skillKey")
	call("skills.skillCard", map[string]string{"skill_key": skill}, "content")
	call("skills.securityVerdicts", empty, "items")
	if catalog {
		var rows []struct {
			SkillKey string
			Install  []struct{ ID, CatalogRevision string }
		}
		if err := json.Unmarshal(skillResults, &rows); err != nil || len(rows) != 1 || rows[0].SkillKey != skill || len(rows[0].Install) != 1 || rows[0].Install[0].ID != "fixture-download" || len(rows[0].Install[0].CatalogRevision) != 64 {
			t.Fatalf("unexpected skill catalog results: %s (%v)", skillResults, err)
		}
		skillRevision = rows[0].Install[0].CatalogRevision
		selection := map[string]string{"skill_key": rows[0].SkillKey, "install_id": rows[0].Install[0].ID, "catalog_revision": strings.Repeat("0", 64)}
		if reply, err := client.Call(ctx, "skills.install", setupParams(t, selection)); err == nil || !strings.Contains(err.Error(), "skill catalog dependency changed") {
			t.Fatalf("stale dependency revision was not rejected as stale: %s (%v)", reply, err)
		}
		selection["catalog_revision"] = skillRevision
		call("skills.install", selection, "ok")
	} else {
		call("skills.install", map[string]string{"name": skill, "install_id": "fixture-download"}, "ok")
	}
	installed, err := os.ReadFile(filepath.Join(root, "home", ".metiq", "bin", "w73-fixture-bin"))
	if err != nil || string(installed) != "W7.3 download fixture" {
		t.Fatalf("skill dependency receipt had no matching file: %v", err)
	}
	call("skills.update", map[string]any{"skill_key": skill, "enabled": false}, "ok")
	if catalog {
		var denied struct {
			OK      bool
			Message string
		}
		reply, err := client.Call(ctx, "skills.install", setupParams(t, map[string]string{"skill_key": skill, "install_id": "fixture-download", "catalog_revision": skillRevision}))
		if err != nil || json.Unmarshal(reply, &denied) != nil || denied.OK || denied.Message != "Skill install option not found" {
			t.Fatalf("disabled skill allowed catalog install: %s (%v)", reply, err)
		}
	}
	if !catalog {
		var archive bytes.Buffer
		zw := zip.NewWriter(&archive)
		entry, err := zw.Create("SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(desktopSkill)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		begin := call("skills.upload.begin", map[string]any{"kind": "skill-archive", "slug": "w73-upload", "sizeBytes": archive.Len()}, "uploadId")
		var uploadID string
		if err := json.Unmarshal(begin, &uploadID); err != nil || uploadID == "" {
			t.Fatal("missing upload receipt")
		}
		chunk := call("skills.upload.chunk", map[string]any{"uploadId": uploadID, "offset": 0, "dataBase64": base64.StdEncoding.EncodeToString(archive.Bytes())}, "receivedBytes")
		var received int
		if err := json.Unmarshal(chunk, &received); err != nil || received != archive.Len() {
			t.Fatal("incorrect upload acknowledgement")
		}
		commit := call("skills.upload.commit", map[string]string{"uploadId": uploadID}, "verdicts")
		var verdicts struct{ Valid bool }
		if err := json.Unmarshal(commit, &verdicts); err != nil || !verdicts.Valid {
			t.Fatal("invalid archive security verdicts")
		}
	}
	const plugin = "w73-fixture"
	pluginRepo := filepath.Join(workspace, plugin)
	if err := os.MkdirAll(pluginRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = pluginRepo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %s: %v: %s", args[0], err, output)
		}
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pluginRepo, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	writePlugin := func(version string) {
		write("index.js", `exports.manifest = {id:"w73-fixture",version:"`+version+`",
			surfaces:{board_widgets:[
				{id:"w73-fixture.card",title:"Card",presentation:"card"},
				{id:"w73-fixture.full",title:"Full Bleed",presentation:"full-bleed"},
				{id:"w73-fixture.flat",title:"Frameless",presentation:"frameless"}
			]}};
			exports.invoke = function() { return {}; };`)
	}
	writePlugin("1.0.0")
	write("openclaw.plugin.json", `{"id":"w73-fixture","name":"W7.3 Fixture","version":"1.0.0","entry":"index.js"}`)
	commitPlugin := func(message string) {
		git("add", ".")
		git("-c", "user.name=Desktop Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", message)
	}
	commitPlugin("initial")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gitCtx, stopGit := context.WithCancel(ctx)
	var served sync.WaitGroup
	served.Add(1)
	go func() {
		defer served.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				cmd := exec.CommandContext(gitCtx, "git", "daemon", "--inetd", "--export-all", "--strict-paths",
					"--base-path="+workspace, filepath.Join(pluginRepo, ".git"))
				socketFile, err := conn.(*net.TCPConn).File()
				if err != nil {
					return
				}
				defer socketFile.Close()
				cmd.Stdin, cmd.Stdout = socketFile, socketFile
				_ = cmd.Run()
			}()
		}
	}()
	defer func() { stopGit(); listener.Close(); served.Wait() }()
	target := map[string]string{"pluginId": plugin}
	spec := "git://" + listener.Addr().String() + "/" + plugin + "/.git"
	call("plugins.install", map[string]any{"plugin_id": plugin, "install": map[string]string{"source": "git", "url": spec}}, "ok")
	call("plugins.inspect", target, "plugin")
	if !catalog {
		call("plugins.setEnabled", map[string]any{"pluginId": plugin, "enabled": true}, "enabled")
		call("plugins.refresh", empty, "reloaded")
	}
	call("plugins.list", empty, "plugins")
	pluginResults := call("plugins.search", map[string]string{"query": plugin}, "results")
	var pluginRevision string
	if catalog {
		var rows []struct{ ID, CatalogID, CatalogRevision string }
		if err := json.Unmarshal(pluginResults, &rows); err != nil || len(rows) != 1 || rows[0].ID != plugin || rows[0].CatalogID != plugin || len(rows[0].CatalogRevision) != 64 {
			t.Fatalf("unexpected plugin catalog results: %s (%v)", pluginResults, err)
		}
		pluginRevision = rows[0].CatalogRevision
		selection := map[string]string{"catalog_id": rows[0].CatalogID, "catalog_revision": strings.Repeat("0", 64)}
		if reply, err := client.Call(ctx, "plugins.install", setupParams(t, selection)); err == nil || !strings.Contains(err.Error(), "plugin catalog source changed") {
			t.Fatalf("stale plugin revision was not rejected as stale: %s (%v)", reply, err)
		}
		selection["catalog_revision"] = pluginRevision
		call("plugins.install", selection, "ok")
	}
	if !catalog {
		var descriptors []struct{ PluginID, Presentation string }
		if err := json.Unmarshal(call("plugins.uiDescriptors", target, "descriptors"), &descriptors); err != nil {
			t.Fatal(err)
		}
		kinds := map[string]bool{}
		for _, desc := range descriptors {
			if desc.PluginID == plugin {
				kinds[desc.Presentation] = true
			}
		}
		for _, kind := range []string{"card", "full-bleed", "frameless"} {
			if !kinds[kind] {
				t.Fatalf("missing live plugin descriptor %s: %+v", kind, descriptors)
			}
		}
		writePlugin("1.1.0")
		write("openclaw.plugin.json", `{"id":"w73-fixture","name":"W7.3 Fixture","version":"1.1.0","entry":"index.js"}`)
		commitPlugin("update")
		var changes []struct{ Status string }
		if err := json.Unmarshal(call("plugins.update", map[string]any{"plugin_ids": []string{plugin}}, "outcomes"), &changes); err != nil || len(changes) != 1 || changes[0].Status != "updated" {
			t.Fatalf("plugin update: %+v, %v", changes, err)
		}
	}
	call("plugins.uninstall", map[string]string{"plugin_id": plugin}, "deletedFiles")
	if catalog {
		if reply, err := client.Call(ctx, "plugins.install", setupParams(t, map[string]string{"catalog_id": plugin, "catalog_revision": pluginRevision})); err == nil || !strings.Contains(strings.ToLower(err.Error()), "not found") {
			t.Fatalf("removed plugin selector did not report not found: %s (%v)", reply, err)
		}
		return
	}

	const server = "w73-fixture"
	mcpServer := sdk.NewServer(&sdk.Implementation{Name: server, Version: "1"}, nil)
	httpServer := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return mcpServer }, nil))
	defer httpServer.Close()
	params := map[string]string{"server": server}
	call("mcp.put", map[string]any{"server": server, "config": map[string]string{"type": "http", "url": httpServer.URL}}, "ok")
	call("mcp.list", empty, "servers")
	call("mcp.get", params, "server")
	call("mcp.authStatus", empty, "servers")
	call("mcp.test", params, "ok")
	call("mcp.reconnect", params, "ok")
	const oauthHost = "https://fixture.example.invalid/authorize"
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fixture","refresh_token":"fixture-refresh","token_type":"Bearer"}`))
	}))
	defer token.Close()
	call("mcp.put", map[string]any{"server": server, "config": map[string]any{
		"type": "http", "url": httpServer.URL, "oauth": map[string]any{
			"enabled": true, "client_id": "fixture", "authorize_url": oauthHost, "token_url": token.URL,
		},
	}}, "ok")
	var browser struct {
		Authorize string `json:"authorize_url"`
		Callback  string `json:"callback_url"`
		ID        string `json:"flowId"`
	}
	start := func() {
		t.Helper()
		raw, err := client.Call(ctx, "mcp.auth.start", setupParams(t, params))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &browser); err != nil || browser.ID == "" || browser.Callback == "" || browser.Authorize == "" {
			t.Fatalf("bad OAuth receipt: %v", err)
		}
		t.Log("W7.3 live: mcp.auth.start")
	}
	state := func(expected string) {
		t.Helper()
		var entries []struct{ ServerName, FlowID, FlowState string }
		if err := json.Unmarshal(call("mcp.authStatus", empty, "servers"), &entries); err != nil ||
			len(entries) != 1 || entries[0].ServerName != server || entries[0].FlowID != browser.ID || entries[0].FlowState != expected {
			t.Fatalf("expected OAuth state %q: %+v, %v", expected, entries, err)
		}
	}
	callback := func(values url.Values, code int) {
		t.Helper()
		auth, err := url.Parse(browser.Authorize)
		if err != nil || auth.Scheme != "https" || auth.Host != "fixture.example.invalid" || auth.User != nil || auth.Query().Get("state") == "" {
			t.Fatal("unexpected OAuth authorization endpoint")
		}
		values.Set("state", auth.Query().Get("state"))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, browser.Callback+"?"+values.Encode(), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != code {
			t.Fatalf("OAuth callback: %d", response.StatusCode)
		}
	}
	start()
	state("pending")
	call("mcp.auth.cancel", map[string]string{"server": server, "flowId": browser.ID}, "flowState")
	state("cancelled")
	start()
	callback(url.Values{"error": {"access_denied"}}, http.StatusBadRequest)
	state("cancelled")
	start()
	callback(url.Values{"code": {"fixture-code"}}, http.StatusOK)
	state("completed")
	call("mcp.auth.refresh", params, "has_refresh_token")
	call("mcp.auth.clear", params, "cleared")
	call("mcp.remove", params, "removed")
}
