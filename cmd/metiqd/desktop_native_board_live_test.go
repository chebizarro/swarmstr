package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	boardpkg "metiq/internal/gateway/board"
	"metiq/pkg/metiqclient"
)

func seedDesktopNativeDescriptor(t *testing.T, root, cfg string) string {
	t.Helper()
	const id = "w73-fixture"
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "index.js")
	const source = `exports.manifest = { id:"w73-fixture", version:"1.0.0",
   surfaces: {
     data_bindings: [{id:"w73-fixture.stats"}],
     action_verbs: [{id:"w73-fixture.advance"}],
     board_widgets: [{id:"w73-fixture.card", title:"Counter",
       data_bindings:["w73-fixture.stats"], action_verbs:["w73-fixture.advance"]}]
   }};
   var counter = 0;
   exports.invoke = function(tool) {
     if (tool === "w73-fixture.advance") counter++;
     return {value:counter};
   };`
	if err := os.WriteFile(entry, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(cfg), &config); err != nil {
		t.Fatal(err)
	}
	config["extra"].(map[string]any)["extensions"] = map[string]any{
		"enabled": true, "load": true, "load_paths": []string{dir},
		"entries":  map[string]any{id: map[string]any{"enabled": true, "plugin_type": "goja", "install_path": entry}},
		"installs": map[string]any{id: map[string]any{"source": "path", "sourcePath": dir, "installPath": entry}},
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func verifyDesktopNativeDescriptor(ctx context.Context, t *testing.T, client *metiqclient.Client) {
	t.Helper()
	if build := client.Features().ServerVersion; build != "v0.1.0-alpha.11.w75n1" {
		t.Fatalf("native board candidate build: %s", build)
	}
	sub, err := client.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: []string{"board.changed"}})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	const session = "w73-native"
	call := func(method string, params any, into any) {
		t.Helper()
		reply, err := client.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if into != nil {
			if err := json.Unmarshal(reply, into); err != nil {
				t.Fatalf("%s reply: %v", method, err)
			}
		}
	}
	changed := func() {
		t.Helper()
		select {
		case event, ok := <-sub.Events:
			if !ok || event.Name != "board.changed" || !strings.Contains(string(event.Payload), session) {
				t.Fatalf("expected board.changed: %+v", event)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	get := func() boardpkg.Widget {
		t.Helper()
		var snapshot boardpkg.Snapshot
		call("board.get", map[string]string{"sessionKey": session}, &snapshot)
		if len(snapshot.Widgets) != 1 {
			t.Fatalf("board.get: %+v", snapshot)
		}
		return snapshot.Widgets[0]
	}
	decide := func(widget boardpkg.Widget, decision string) {
		call("board.widget.grant", map[string]any{"sessionKey": session, "name": widget.Name,
			"revision": widget.Revision, "instance_id": widget.InstanceID, "decision": decision}, nil)
		changed()
	}
	call("board.widget.put", map[string]any{"sessionKey": session, "name": "stats",
		"content": map[string]string{"kind": "native-descriptor", "descriptorId": "w73-fixture.card"}}, nil)
	changed()
	pending := get()
	if pending.GrantState != boardpkg.GrantPending || pending.ViewTicket != "" {
		t.Fatalf("pending widget: %+v", pending)
	}
	decide(pending, boardpkg.GrantGranted)
	granted := get()
	if granted.ViewTicket == "" || granted.FrameURL != "" {
		t.Fatalf("expected native-only view ticket")
	}
	read := func(want int) {
		var result struct{ Result struct{ Value *int } }
		call("board.data.read", map[string]string{"ticket": granted.ViewTicket, "bindingId": "w73-fixture.stats"}, &result)
		if result.Result.Value == nil || *result.Result.Value != want {
			t.Fatalf("binding expected value %d, got %+v", want, result)
		}
	}
	read(0)
	args := setupParams(t, map[string]string{"ticket": granted.ViewTicket, "action": "w73-fixture.advance"})
	call("board.action", args, nil)
	changed()
	read(1)
	decide(granted, boardpkg.GrantRejected)
	if _, err := client.Call(ctx, "board.action", args); err == nil {
		t.Fatal("revoked ticket still works")
	}
	t.Log("W7.3 live native descriptor: binding, action, invalidations, revocation")
}
