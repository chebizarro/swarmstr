package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	terminalpkg "metiq/internal/gateway/terminal"
	"metiq/pkg/metiqclient"
)

type desktopTerminalFixture struct {
	t    *testing.T
	ctx  context.Context
	dial func() *metiqclient.Client
}

func (f desktopTerminalFixture) call(c *metiqclient.Client, method string, params any, dst any) {
	f.t.Helper()
	payload, err := c.Call(f.ctx, method, setupParams(f.t, params))
	if err != nil {
		f.t.Fatalf("%s: %v", method, err)
	}
	switch method {
	case "terminal.input", "terminal.resize", "terminal.close":
		var receipt struct{ OK bool }
		if json.Unmarshal(payload, &receipt) != nil || !receipt.OK {
			f.t.Fatalf("%s not accepted: %s", method, payload)
		}
	}
	if dst != nil && json.Unmarshal(payload, dst) != nil {
		f.t.Fatalf("%s: invalid response %s", method, payload)
	}
}

func (f desktopTerminalFixture) events(c *metiqclient.Client, capacity int) *metiqclient.Subscription {
	f.t.Helper()
	sub, err := c.Subscribe(f.ctx, metiqclient.SubscriptionSpec{Events: []string{"terminal.data", "terminal.exit"}, BufferSize: capacity})
	if err != nil {
		f.t.Fatal(err)
	}
	return sub
}

func (f desktopTerminalFixture) open(c *metiqclient.Client) string {
	f.t.Helper()
	if want := os.Getenv("METIQ_W99_EXPECT_BUILD"); want != "" && c.Features().ServerVersion != want {
		f.t.Fatalf("W9.9 hello build %q, want %q", c.Features().ServerVersion, want)
	}
	var capability struct {
		Encodings []string
		User      string
	}
	f.call(c, "terminal.list", map[string]any{}, &capability)
	if !slices.Contains(capability.Encodings, "base64") || capability.User == "" {
		f.t.Fatal("daemon did not advertise terminal encoding and user")
	}
	var opened struct{ SessionID, Cwd string }
	f.call(c, "terminal.open", map[string]any{"encoding": "base64", "detachOnDisconnect": true, "rows": 25, "cols": 80}, &opened)
	if opened.SessionID == "" || opened.Cwd == "" {
		f.t.Fatal("terminal open omitted session or directory")
	}
	return opened.SessionID
}

// The main conformance chat stream is already subscribed. Deliberately leave
// the bounded terminal subscription unread while the normal fixture chat runs.
func (f desktopTerminalFixture) flood() (*metiqclient.Client, string) {
	term := f.dial()
	id := f.open(term)
	_ = f.events(term, 1)
	params := setupParams(f.t, map[string]any{"session_id": id,
		"data": "head -c 3145728 /dev/zero | tr '\\000' x\n"})
	_, err := term.Call(f.ctx, "terminal.input", params)
	if err != nil && !errors.Is(err, metiqclient.ErrOverflow) && !errors.Is(err, metiqclient.ErrIndeterminate) {
		f.t.Fatalf("flood input: %v", err)
	}
	return term, id
}

func (f desktopTerminalFixture) afterChat(c *metiqclient.Client, id string) {
	select {
	case <-c.Done():
	case <-f.ctx.Done():
		f.t.Fatal("terminal flood did not overflow the dedicated connection")
	}
	if !errors.Is(c.State().Err, metiqclient.ErrOverflow) {
		f.t.Fatalf("terminal ended without overflow: %v", c.State().Err)
	}
	clean := f.dial()
	f.call(clean, "terminal.attach", map[string]string{"session_id": id, "encoding": "base64"}, nil)
	f.call(clean, "terminal.close", map[string]string{"session_id": id}, nil)
	f.t.Log("TerminalFloodDoesNotDropChat: separate live sockets, terminal overflow and completed chat run")
}

func (f desktopTerminalFixture) replay() {
	term := f.dial()
	id := f.open(term)
	sub := f.events(term, 32)
	f.call(term, "terminal.resize", map[string]any{"session_id": id, "cols": 120, "rows": 30}, nil)
	var uploaded struct {
		Path string
		Size int
	}
	const text = "desktop terminal upload"
	f.call(term, "terminal.upload", map[string]any{"session_id": id, "name": "w99-live.txt",
		"contentBase64": base64.StdEncoding.EncodeToString([]byte(text))}, &uploaded)
	if uploaded.Path == "" || uploaded.Size != len(text) {
		f.t.Fatal("upload receipt mismatch")
	}
	f.call(term, "terminal.input", map[string]string{"session_id": id,
		"data": "stty size; cat w99-live.txt; head -c 524288 /dev/zero | tr '\\000' x; printf 'W99_%s\\n' COMPLETE\n"}, nil)
	buf := []byte{}
	var first, last int64
	for !bytes.Contains(buf, []byte("W99_COMPLETE")) {
		select {
		case event, ok := <-sub.Events:
			if !ok {
				f.t.Fatalf("replay source lost: %v", sub.State().Err)
			}
			var chunk terminalpkg.Base64DataEvent
			if event.Name != "terminal.data" || json.Unmarshal(event.Payload, &chunk) != nil ||
				chunk.SessionID != id || chunk.Offset <= last {
				f.t.Fatal("invalid terminal chunk")
			}
			raw, err := base64.StdEncoding.DecodeString(chunk.DataBase64)
			if err != nil {
				f.t.Fatal(err)
			}
			if first == 0 {
				first = chunk.Offset
			}
			last = chunk.Offset
			buf = append(buf, raw...)
		case <-f.ctx.Done():
			f.t.Fatal("did not receive terminal completion marker")
		}
	}
	if !bytes.Contains(buf, []byte("30 120")) || !bytes.Contains(buf, []byte(text)) {
		f.t.Fatal("shell did not observe resize and staged file")
	}
	_ = term.Close()
	peer := f.dial()
	var replay struct {
		BufferBase64 string
		Offset       int64
	}
	f.call(peer, "terminal.attach", map[string]string{"session_id": id, "encoding": "base64"}, &replay)
	raw, err := base64.StdEncoding.DecodeString(replay.BufferBase64)
	if err != nil || replay.Offset < last || replay.Offset-int64(len(raw)) <= first ||
		!bytes.Contains(raw, []byte("W99_COMPLETE")) {
		f.t.Fatal("reattach did not preserve the expected replay gap")
	}
	exits := f.events(peer, 32)
	f.call(peer, "terminal.close", map[string]string{"session_id": id}, nil)
	for {
		select {
		case event, ok := <-exits.Events:
			if !ok {
				f.t.Fatal("terminal event stream ended before terminal.exit")
			}
			if event.Name == "terminal.exit" {
				var exit terminalpkg.ExitEvent
				if json.Unmarshal(event.Payload, &exit) != nil || exit.SessionID != id {
					f.t.Fatal("incorrect terminal.exit")
				}
				goto done
			}
		case <-f.ctx.Done():
			f.t.Fatal("terminal.exit not received")
		}
	}
done:
	f.t.Log("Live base64 replay gap, resize and upload verified; widget marker is covered separately")
}

// Use an explicitly provided fixture parent outside the OS temporary area.
// This test creates a managed worktree to check the actual read-only review
// wire contract, then discards the synthetic checkout with the fixture.
func (f desktopTerminalFixture) review(readOnly *metiqclient.Client, root string) {
	repo := filepath.Join(root, "fixture-repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		f.t.Fatal(err)
	}
	write := func(dir, contents string) {
		if err := os.WriteFile(filepath.Join(dir, "review.txt"), []byte(contents), 0600); err != nil {
			f.t.Fatal(err)
		}
	}
	write(repo, "before\n")
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "review.txt"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Fixture"}} {
		cmd := exec.CommandContext(f.ctx, "git", args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + filepath.Join(root, "home"), "GIT_CONFIG_NOSYSTEM=1"}
		if output, err := cmd.CombinedOutput(); err != nil {
			f.t.Fatalf("fixture git: %s %v", output, err)
		}
	}
	admin := f.dial()
	var tree struct{ ID, Path string }
	f.call(admin, "worktrees.create", map[string]string{"repoRoot": repo, "name": "review"}, &tree)
	if tree.ID == "" || tree.Path == "" {
		f.t.Fatal("worktree create omitted fixture ID or path")
	}
	write(tree.Path, "after\n")
	var listing struct{ Worktrees []struct{ ID string } }
	f.call(readOnly, "worktrees.list", map[string]any{}, &listing)
	if len(listing.Worktrees) != 1 || listing.Worktrees[0].ID != tree.ID {
		f.t.Fatal("worktree not listed")
	}
	var state struct{ Files []struct{ Path string } }
	params := map[string]string{"id": tree.ID}
	f.call(readOnly, "worktrees.status", params, &state)
	if len(state.Files) != 1 || state.Files[0].Path != "review.txt" {
		f.t.Fatal("worktree status missing file")
	}
	var diff struct{ Files []struct{ Patch string } }
	f.call(readOnly, "worktrees.diff", params, &diff)
	if len(diff.Files) != 1 || !bytes.Contains([]byte(diff.Files[0].Patch), []byte("+after")) {
		f.t.Fatal("worktree patch missing edit")
	}
	write(tree.Path, "before\n")
	f.call(admin, "worktrees.remove", params, nil)
	f.t.Log("Live managed worktree list, status and unified patch read under non-admin grant")
}
