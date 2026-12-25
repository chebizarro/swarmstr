package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/config"
)

func TestDoctorCLIPreservesReportAndUsesDefaultBootstrap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("METIQ_ADMIN_ADDR", "")
	t.Setenv("METIQ_ADMIN_TOKEN", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("missing CLI bootstrap auth")
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "POST /call":
			var request struct{ Method string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Method != "doctor.memory.status" {
				t.Error("unexpected memory request")
			}
			fmt.Fprint(w, `{"ok":true,"result":{"index":{"entry_count":2,"session_count":1}}}`)
		case "GET /status":
			fmt.Fprint(w, `{"relays":["wss://fixture.invalid"]}`)
		default:
			t.Error("unexpected doctor endpoint")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	path, err := config.DefaultBootstrapPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	value, _ := json.Marshal(map[string]string{"admin_listen_addr": strings.TrimPrefix(server.URL, "http://"), "admin_token": "fixture-token"})
	if err := os.WriteFile(path, value, 0600); err != nil {
		t.Fatal(err)
	}
	stdout, err := captureStdout(t, func() error { return runDoctor([]string{"--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Checks []struct {
			Name, Message string
			OK            bool
		}
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"admin reachable": "ok", "bootstrap file": path, "memory index": "2 docs / 1 sessions", "relay config": "1 relay(s) configured"}
	if len(result.Checks) != len(want) {
		t.Fatalf("unexpected CLI report: %s", stdout)
	}
	for _, c := range result.Checks {
		if msg, ok := want[c.Name]; !ok || msg != c.Message || !c.OK {
			t.Fatalf("unexpected CLI check: %+v", c)
		}
		delete(want, c.Name)
	}
}
