package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"metiq/internal/agent"
)

type script func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error)

func (s script) Chat(ctx context.Context, m []agent.LLMMessage, d []agent.ToolDefinition, _ agent.ChatOptions) (*agent.LLMResponse, error) {
	return s(ctx, m, d)
}
func (s script) Generate(ctx context.Context, t agent.Turn) (agent.ProviderResult, error) {
	r, err := agent.RunAgenticLoop(ctx, agent.AgenticLoopConfig{Provider: s, InitialMessages: []agent.LLMMessage{{Role: "user", Content: t.UserText}},
		Tools: t.Tools, Executor: t.Executor, MaxIterations: t.MaxAgenticIterations, ForceText: !t.StopAtAgenticIterationLimit, ToolPolicy: t.ToolPolicy, ToolEventSink: t.ToolEventSink,
		ContextWindowTokens: t.ContextWindowTokens})
	if r == nil {
		return agent.ProviderResult{}, err
	}
	return agent.ProviderResult{Text: r.Content, Outcome: r.Outcome, StopReason: r.StopReason, Usage: r.Usage}, err
}

type harness struct {
	t   *testing.T
	enc *json.Encoder
	dec *json.Decoder
}
type response struct {
	ID     int
	Result json.RawMessage
	Error  *rpcError
}

func pipes(t *testing.T, h hostPolicy, s script) harness {
	t.Helper()
	stdin, send := io.Pipe()
	recv, stdout := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer stdout.Close()
		done <- serve(stdin, stdout, h, func(turnParams) (agent.Provider, error) { return s, nil })
	}()
	t.Cleanup(func() {
		send.Close()
		recv.Close()
		if err := <-done; err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Error(err)
		}
	})
	return harness{t, json.NewEncoder(send), json.NewDecoder(recv)}
}
func (h harness) send(id int, method string, p any) {
	h.t.Helper()
	if err := h.enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": p}); err != nil {
		h.t.Fatal(err)
	}
}
func (h harness) receive() response {
	h.t.Helper()
	var r response
	if err := h.dec.Decode(&r); err != nil {
		h.t.Fatal(err)
	}
	return r
}
func (h harness) result(id int) result {
	h.t.Helper()
	r := h.receive()
	var out result
	if r.ID != id || r.Error != nil || json.Unmarshal(r.Result, &out) != nil {
		h.t.Fatalf("unexpected response: %+v", r)
	}
	return out
}
func params(dir string, names ...string) turnParams {
	return turnParams{Instructions: "System text", Input: "Work on the file", Workspace: dir, Model: "gpt-test", Allowed: names}
}
func requestTool(id int, name string, args map[string]any) (*agent.LLMResponse, error) {
	return &agent.LLMResponse{NeedsToolResults: true, ToolCalls: []agent.ToolCall{{ID: fmt.Sprint(id), Name: name, Args: args}}}, nil
}
func finish() (*agent.LLMResponse, error) {
	return &agent.LLMResponse{Content: "done", Usage: agent.ProviderUsage{OutputTokens: 2}}, nil
}

func TestProtocolFilesAndPolicy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "original"), []byte("read me"), 0600); err != nil {
		t.Fatal(err)
	}
	n := 0
	host := hostPolicy{Tools: []string{"read_file", "write_file", "git_status"}}
	h := pipes(t, host, func(_ context.Context, m []agent.LLMMessage, d []agent.ToolDefinition) (*agent.LLMResponse, error) {
		n++
		names := []string{}
		for _, def := range d {
			names = append(names, def.Name)
		}
		if slices.Contains(names, "git_status") || slices.Contains(names, "git_push") {
			return nil, errors.New("policy supplied unauthorized definitions")
		}
		switch n {
		case 1:
			return requestTool(n, "read_file", map[string]any{"path": "original"})
		case 2:
			if !strings.Contains(m[len(m)-1].Content, "read me") {
				return nil, errors.New("missing read result")
			}
			return requestTool(n, "write_file", map[string]any{"path": "new", "content": "sentinel secret"})
		case 3:
			return requestTool(n, "git_push", nil) // outside host
		case 4:
			return requestTool(n, "git_status", nil) // outside turn
		default:
			return finish()
		}
	})
	h.send(1, "initialize", nil)
	if r := h.receive(); r.ID != 1 || r.Error != nil || !strings.Contains(string(r.Result), "git_push") {
		t.Fatalf("initialize: %+v", r)
	}
	h.send(2, "turn.run", params(dir, "read_file", "write_file", "git_push"))
	r := h.result(2)
	if r.Outcome != "completed" || r.Text != "done" || r.Usage == nil || r.Usage.OutputTokens != 2 || len(r.Calls) != 4 || !r.Calls[0].Success || !r.Calls[1].Success || r.Calls[2].Success || r.Calls[3].Success {
		t.Fatalf("%+v", r)
	}
	if report, _ := json.Marshal(r); strings.Contains(string(report), "sentinel secret") {
		t.Fatal("unredacted arguments")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "new")); err != nil || string(data) != "sentinel secret" {
		t.Fatal("missing write")
	}
}

func TestProtocolCancelAndBusy(t *testing.T) {
	started := make(chan struct{})
	h := pipes(t, hostPolicy{}, func(ctx context.Context, _ []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	p := params(t.TempDir())
	h.send(1, "turn.run", p)
	<-started
	h.send(2, "turn.run", p)
	if r := h.receive(); r.Error == nil || r.Error.Code != -32001 {
		t.Fatal(r)
	}
	h.send(3, "turn.cancel", nil)
	for range 2 {
		r := h.receive()
		if r.Error != nil || (r.ID == 1 && !strings.Contains(string(r.Result), `"outcome":"cancelled"`)) ||
			(r.ID == 3 && string(r.Result) != `{"cancelled":true}`) || (r.ID != 1 && r.ID != 3) {
			t.Fatal(r)
		}
	}
}

func TestProtocolTimeout(t *testing.T) {
	h := pipes(t, hostPolicy{}, func(ctx context.Context, _ []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	p := params(t.TempDir())
	p.Limits.TimeoutMS = 25
	h.send(1, "turn.run", p)
	if r := h.result(1); r.Outcome != "limit" {
		t.Fatalf("%+v", r)
	}
}

func TestProtocolStepLimit(t *testing.T) {
	dir := t.TempDir()
	n := 0
	h := pipes(t, hostPolicy{Tools: []string{"write_file"}}, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		n++
		return requestTool(n, "write_file", map[string]any{"path": fmt.Sprint(n), "content": "ok"})
	})
	p := params(dir, "write_file")
	p.Limits.MaxSteps = 1
	h.send(1, "turn.run", p)
	r := h.result(1)
	if r.Outcome != "limit" || len(r.Calls) != 1 || !r.Calls[0].Success || n != 2 {
		t.Fatalf("%+v rounds=%d", r, n)
	}
	if _, err := os.Stat(filepath.Join(dir, "2")); !os.IsNotExist(err) {
		t.Fatal("executed beyond limit")
	}
}

func TestProtocolGit(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "absent-global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(root, "absent-system"))
	dir := filepath.Join(root, "checkout")
	remote := filepath.Join(root, "remote.git")
	git := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Dir = cwd
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %s: %v: %s", args[0], err, data)
		}
		return strings.TrimSpace(string(data))
	}
	git(root, "init", "--initial-branch=main", dir)
	git(root, "init", "--bare", "--initial-branch=main", remote)
	git(dir, "commit", "--allow-empty", "-m", "base")
	git(dir, "remote", "add", "origin", remote)
	git(dir, "remote", "add", "offline", filepath.Join(root, "missing.git"))
	git(dir, "remote", "add", "auth", "thetefixture://example.invalid/repo")
	git(dir, "push", "origin", "main")
	git(dir, "remote", "set-head", "origin", "main")
	git(dir, "switch", "-c", "work")
	s := gitSettings{"work", "origin", "Thete Fixture", "thete@example.invalid"}
	fixed := s
	fixed.Remote = ""
	missing := filepath.Join(root, "missing.git")
	const denied = "thetefixture://example.invalid/repo"
	host := hostPolicy{Tools: []string{"git_commit", "git_push"}, Settings: settings{Git: fixed},
		Remotes: map[string]string{"origin": remote, "offline": missing, "auth": denied}}
	if !host.valid() {
		t.Fatal("invalid fixture policy")
	}
	p := params(dir, "git_commit", "git_push")
	p.Settings.Git = &s
	if err := os.WriteFile(filepath.Join(dir, "change"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, hook := range []string{filepath.Join(dir, ".git", "hooks", "pre-commit"), filepath.Join(remote, "hooks", "pre-receive")} {
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 91\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	h := pipes(t, host, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		n++
		if n == 1 {
			return requestTool(n, "git_commit", map[string]any{"message": "fixture change"})
		}
		if n == 2 {
			return requestTool(n, "git_push", nil)
		}
		return finish()
	})
	h.send(1, "turn.run", p)
	r := h.result(1)
	if r.Outcome != "completed" || len(r.Calls) != 2 || !r.Calls[0].Success || !r.Calls[1].Success {
		t.Fatalf("%+v", r)
	}
	if git(remote, "rev-parse", "refs/heads/work") != git(dir, "rev-parse", "HEAD") {
		t.Fatal("work branch not pushed")
	}
	if got := git(dir, "log", "-1", "--format=%an <%ae>"); got != "Thete Fixture <thete@example.invalid>" {
		t.Fatal(got)
	}
	if git(remote, "rev-parse", "main") == git(dir, "rev-parse", "HEAD") {
		t.Fatal("default branch changed")
	}

	for _, tc := range []struct {
		name           string
		setup, restore func()
		tool           string
		args           map[string]any
	}{
		{"wrong branch", func() { git(dir, "switch", "main") }, func() { git(dir, "switch", "work") }, "git_commit", map[string]any{"message": "bad"}},
		{"detached", func() { git(dir, "switch", "--detach") }, func() { git(dir, "switch", "work") }, "git_push", nil},
		{"remote default", func() { git(remote, "symbolic-ref", "HEAD", "refs/heads/work") }, func() { git(remote, "symbolic-ref", "HEAD", "refs/heads/main") }, "git_push", nil},
		{"changed fetch and push URL", func() { git(dir, "remote", "set-url", "origin", missing) }, func() { git(dir, "remote", "set-url", "origin", remote) }, "git_push", nil},
		{"dangling default", func() { git(remote, "symbolic-ref", "HEAD", "refs/heads/missing") }, func() { git(remote, "symbolic-ref", "HEAD", "refs/heads/main") }, "git_push", nil},
		{"push URL override", func() { git(dir, "remote", "set-url", "--push", "origin", root) }, func() { git(dir, "config", "--unset", "remote.origin.pushurl") }, "git_push", nil},
		{"filter config", func() { git(dir, "config", "filter.example.clean", "false") }, func() { git(dir, "config", "--remove-section", "filter.example") }, "git_commit", map[string]any{"message": "bad"}},
		{"merge in progress", func() {
			if err := os.WriteFile(filepath.Join(dir, ".git", "MERGE_HEAD"), []byte(git(dir, "rev-parse", "HEAD")+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}, func() {
			if err := os.Remove(filepath.Join(dir, ".git", "MERGE_HEAD")); err != nil {
				t.Fatal(err)
			}
		}, "git_commit", map[string]any{"message": "bad"}},
		{"force", nil, nil, "git_push", map[string]any{"force": true}},
		{"tag", nil, nil, "git_push", map[string]any{"tag": "v1"}},
		{"amend", nil, nil, "git_commit", map[string]any{"message": "bad", "amend": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
				defer tc.restore()
			}
			n := 0
			h := pipes(t, host, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
				n++
				if n == 1 {
					return requestTool(n, tc.tool, tc.args)
				}
				return finish()
			})
			h.send(1, "turn.run", p)
			if r := h.result(1); len(r.Calls) != 1 || r.Calls[0].Success {
				t.Fatalf("%+v", r)
			}
		})
	}
	// Replace the remote work tip with an unrelated commit. The harness must
	// not overwrite it, even though the configured source/target refs match.
	unrelated := git(remote, "commit-tree", "refs/heads/main^{tree}", "-m", "unrelated")
	git(remote, "update-ref", "refs/heads/work", unrelated)
	attempts := 0
	refuse := pipes(t, host, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		attempts++
		if attempts == 1 {
			return requestTool(attempts, "git_push", nil)
		}
		return finish()
	})
	refuse.send(1, "turn.run", p)
	if r := refuse.result(1); len(r.Calls) != 1 || r.Calls[0].Success {
		t.Fatalf("%+v", r)
	}
	if got := git(remote, "rev-parse", "refs/heads/work"); got != unrelated {
		t.Fatal("non-fast-forward push modified remote")
	}

	// Exercise a second listed name via an unreachable local endpoint and a
	// custom helper through the deployment PATH. No network is contacted.
	helper := filepath.Join(root, "git-remote-thetefixture")
	marker := filepath.Join(root, "helper-called")
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("THETE_HELPER_MARKER", marker)
	t.Setenv("THETE_HELPER_HEAD", git(remote, "rev-parse", "main"))
	if err := os.WriteFile(helper, []byte(`#!/bin/sh
[ "$GIT_TERMINAL_PROMPT" = 0 ] || exit 2
while IFS= read -r line; do
 case "$line" in
  capabilities) printf 'push\n\n' ;;
  list|'list for-push')
   printf '@refs/heads/main HEAD\n%s refs/heads/main\n\n' "$THETE_HELPER_HEAD" ;;
  'push refs/heads/work:refs/heads/work')
   touch "$THETE_HELPER_MARKER"
   echo "authentication failed for https://fixture-user:fixture-pass@example.invalid/repo" >&2
   IFS= read -r end
   printf 'error refs/heads/work authentication failed\n\n'
   exit 0 ;;
  '') exit 0 ;;

  *) exit 2 ;;
 esac
done
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, remoteName := range []string{"offline", "auth"} {
		t.Run(remoteName, func(t *testing.T) {
			p2 := p
			gitSelection := s
			gitSelection.Remote = remoteName
			p2.Settings.Git = &gitSelection
			n := 0
			h := pipes(t, host, func(_ context.Context, m []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
				n++
				if n == 1 {
					return requestTool(n, "git_push", nil)
				}
				// Echo the complete tool response so the test verifies both model input
				// and the final RPC payload are safe.
				return &agent.LLMResponse{Content: m[len(m)-1].Content}, nil
			})
			h.send(1, "turn.run", p2)
			r := h.result(1)
			if len(r.Calls) != 1 || r.Calls[0].Success || !strings.Contains(r.Text, "transport or authentication failed") ||
				strings.Contains(r.Text, "fixture-user") || strings.Contains(r.Text, "fixture-pass") {
				t.Fatal("missing or unredacted transport refusal")
			}
			if remoteName == "auth" {
				if _, err := os.Stat(marker); err != nil {
					t.Fatal("helper did not run with terminal prompts disabled")
				}
			}
		})
	}
	for _, s2 := range []gitSettings{{"main", "origin", s.AuthorName, s.AuthorEmail}, {"work", "other", s.AuthorName, s.AuthorEmail}, {"work", "origin", "Other", s.AuthorEmail}} {
		p.Settings.Git = &s2
		h.send(2, "turn.run", p)
		if got := h.receive(); got.Error == nil || got.Error.Code != -32602 {
			t.Fatal(got)
		}
	}
}

func TestWorkspaceFileRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, ".git", "config")
	if err := os.WriteFile(secret, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(dir, "hardlink")); err != nil {
		t.Fatal(err)
	}
	w, err := openWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.root.Close()
	for _, path := range []string{".git/config", ".GIT/config", "alias/config", "hardlink", "../escape", secret} {
		for _, write := range []bool{false, true} {
			if _, err := w.file(map[string]any{"path": path, "content": "bad"}, write); err == nil {
				t.Errorf("accepted %q (write=%v)", path, write)
			}
		}
	}
	if got, err := os.ReadFile(secret); err != nil || string(got) != "fixture" {
		t.Fatal("metadata modified")
	}
}

func TestDependencyClosure(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "./cmd/thete")
	cmd.Dir = "../.."
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range strings.Fields(string(data)) {
		for _, prefix := range []string{"metiq/internal/gateway", "metiq/internal/admin", "metiq/internal/plugins", "metiq/internal/memory", "metiq/internal/webui", "metiq/internal/cron", "metiq/internal/nostr", "fiatjaf.com/nostr", "git.sharegap.net/cascadia"} {
			if pkg == prefix || strings.HasPrefix(pkg, prefix+"/") {
				t.Errorf("forbidden dependency: %s", pkg)
			}
		}
	}
}

func TestProtocolGitBranchPolicy(t *testing.T) {
	dir := t.TempDir()
	host := hostPolicy{
		Tools: []string{"git_push"}, Remotes: map[string]string{"origin": dir},
		Settings: settings{Git: gitSettings{Branch: "task/*", AuthorName: "Fixture", AuthorEmail: "fixture@example.invalid"}},
	}
	if !host.valid() {
		t.Fatal("valid host pattern rejected")
	}
	for _, bad := range []string{"task/*/leaf", "task/**", "task/../*"} {
		invalid := host
		invalid.Settings.Git.Branch = bad
		if invalid.valid() {
			t.Errorf("accepted invalid host branch policy %q", bad)
		}
	}
	h := pipes(t, host, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		return finish()
	})
	for i, tc := range []struct {
		branch string
		valid  bool
	}{
		{"task/one", true}, {"task/two/subtask", true}, {"other/one", false}, {"task/*", false}, {"task/../one", false},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			p := params(dir)
			selected := host.Settings.Git
			selected.Branch = tc.branch
			selected.Remote = "origin"
			p.Settings.Git = &selected
			h.send(i+1, "turn.run", p)
			r := h.receive()
			if r.ID != i+1 || (tc.valid && r.Error != nil) || (!tc.valid && (r.Error == nil || r.Error.Code != -32602)) {
				t.Fatalf("unexpected response to branch selection: %+v", r)
			}
		})
	}
}

func TestProtocolDeclaredOutcome(t *testing.T) {
	for _, tc := range []struct {
		name           string
		outcomes       []outcomeDefinition
		selected, text string
		wantCall       bool
	}{
		{name: "declared", outcomes: []outcomeDefinition{{"done", "Work finished"}, {"deferred", "Work deferred"}}, selected: "deferred", text: "  Try again later.\n", wantCall: true},
		{name: "empty final text", outcomes: []outcomeDefinition{{"done", "Work finished"}}, selected: "done", wantCall: true},
		{name: "undeclared", outcomes: []outcomeDefinition{{"done", "Work finished"}}, selected: "other", text: "discarded", wantCall: true},
		{name: "not called", outcomes: []outcomeDefinition{{"done", "Work finished"}}},
		{name: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := 0
			h := pipes(t, hostPolicy{Tools: []string{"write_file"}}, func(_ context.Context, _ []agent.LLMMessage, defs []agent.ToolDefinition) (*agent.LLMResponse, error) {
				n++
				i := slices.IndexFunc(defs, func(def agent.ToolDefinition) bool { return def.Name == finishTurn })
				if (i >= 0) != (len(tc.outcomes) > 0) {
					return nil, errors.New("finish_turn exposure differs from declarations")
				}
				if i >= 0 {
					def := defs[i]
					if len(def.Parameters.Properties["outcome"].Enum) != len(tc.outcomes) || !strings.Contains(def.Description, tc.outcomes[0].Description) {
						return nil, errors.New("missing outcome definitions")
					}
				}
				if n == 1 && tc.wantCall {
					response, err := requestTool(n, finishTurn, map[string]any{"outcome": tc.selected, "text": tc.text})
					if tc.selected != "other" {
						// Later calls from the same response must not run after completion.
						response.ToolCalls = append(response.ToolCalls, agent.ToolCall{ID: "later", Name: "write_file", Args: map[string]any{"path": "later", "content": "unexpected"}})
					}
					return response, err
				}
				return finish()
			})
			p := params(dir, "write_file")
			p.Outcomes = tc.outcomes
			h.send(1, "turn.run", p)
			r := h.result(1)
			wantCalls, wantSamples := 0, 1
			wantText, wantOutcome := "done", ""
			if tc.wantCall {
				wantCalls = 1
				if tc.selected == "other" {
					wantSamples = 2
				} else {
					wantText, wantOutcome = tc.text, tc.selected
				}
			}
			if r.Outcome != "completed" || r.Text != wantText || r.DeclaredOutcome != wantOutcome || len(r.Calls) != wantCalls || n != wantSamples {
				t.Fatalf("unexpected completion: %+v, samples=%d", r, n)
			}
			if wantCalls > 0 && (r.Calls[0].Name != finishTurn || r.Calls[0].Success != (wantOutcome != "")) {
				t.Fatalf("unexpected finish_turn receipt: %+v", r.Calls[0])
			}
			if _, err := os.Stat(filepath.Join(dir, "later")); !os.IsNotExist(err) {
				t.Fatal("executed a tool after finish_turn")
			}
		})
	}
}

func TestProtocolRejectsInvalidOutcomes(t *testing.T) {
	h := pipes(t, hostPolicy{}, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		return finish()
	})
	p := params(t.TempDir())
	for i, list := range [][]outcomeDefinition{{{Name: ""}}, {{Name: " "}}, {{Name: "same"}, {Name: "same"}}} {
		p.Outcomes = list
		h.send(i+1, "turn.run", p)
		if r := h.receive(); r.Error == nil || r.Error.Code != -32602 {
			t.Fatalf("expected invalid params: %+v", r)
		}
	}
}

func toolResults(m []agent.LLMMessage) []string {
	var out []string
	for _, msg := range m {
		if msg.Role == "tool" {
			out = append(out, msg.Content)
		}
	}
	return out
}

// A turn that names no context window must still hand tool results to the
// model intact. With the window left at zero the loop blanked every result.
func TestProtocolToolResultsReachModel(t *testing.T) {
	body := strings.Repeat("package stats // a line of source the model must be able to read\n", 12)
	for _, window := range []int{0, 8192} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "stats.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		n := 0
		var seen []string
		h := pipes(t, hostPolicy{Tools: []string{"read_file"}}, func(_ context.Context, m []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
			n++
			if n <= 2 {
				return requestTool(n, "read_file", map[string]any{"path": "stats.go"})
			}
			seen = toolResults(m)
			return finish()
		})
		p := params(dir, "read_file")
		p.Limits.ContextWindowTokens = window
		h.send(1, "turn.run", p)
		if r := h.result(1); r.Outcome != "completed" || len(r.Calls) != 2 {
			t.Fatalf("window=%d: %+v", window, r)
		}
		if len(seen) != 2 || seen[0] != body || seen[1] != body {
			t.Fatalf("window=%d: tool results did not reach the model: %q", window, seen)
		}
	}
}

func TestProtocolRejectsInvalidContextWindow(t *testing.T) {
	h := pipes(t, hostPolicy{}, func(context.Context, []agent.LLMMessage, []agent.ToolDefinition) (*agent.LLMResponse, error) {
		return finish()
	})
	p := params(t.TempDir())
	for i, window := range []int{-1, 1, minContextWindowTokens - 1, maxContextWindowTokens + 1} {
		p.Limits.ContextWindowTokens = window
		h.send(i+1, "turn.run", p)
		if r := h.receive(); r.Error == nil || r.Error.Code != -32602 {
			t.Fatalf("window=%d: expected invalid params: %+v", window, r)
		}
	}
}

func TestProtocolTestRunReportsOutput(t *testing.T) {
	for _, c := range []struct {
		script  string
		success bool
		want    []string
	}{
		{"echo passed-line; echo warning-line >&2", true, []string{"passed-line", "warning-line"}},
		{"echo failing-assertion; echo panic-trace >&2; exit 3", false, []string{"tests failed", "exit status 3", "failing-assertion", "panic-trace"}},
	} {
		n := 0
		var seen []string
		host := hostPolicy{Tools: []string{"test_run"}}
		host.Settings.TestCommand = []string{"/bin/sh", "-c", c.script}
		h := pipes(t, host, func(_ context.Context, m []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
			n++
			if n == 1 {
				return requestTool(n, "test_run", nil)
			}
			seen = toolResults(m)
			return finish()
		})
		h.send(1, "turn.run", params(t.TempDir(), "test_run"))
		r := h.result(1)
		if len(r.Calls) != 1 || r.Calls[0].Success != c.success || len(seen) != 1 {
			t.Fatalf("%q: %+v results=%q", c.script, r, seen)
		}
		for _, want := range c.want {
			if !strings.Contains(seen[0], want) {
				t.Fatalf("%q: result %q lacks %q", c.script, seen[0], want)
			}
		}
	}
}

func TestProtocolMissingPathsAreNamed(t *testing.T) {
	n := 0
	var seen []string
	h := pipes(t, hostPolicy{Tools: []string{"read_file"}}, func(_ context.Context, m []agent.LLMMessage, _ []agent.ToolDefinition) (*agent.LLMResponse, error) {
		n++
		switch n {
		case 1:
			return requestTool(n, "read_file", map[string]any{"path": "absent.md"})
		case 2:
			return requestTool(n, "read_file", map[string]any{"path": "absent/spec.md"})
		}
		seen = toolResults(m)
		return finish()
	})
	h.send(1, "turn.run", params(t.TempDir(), "read_file"))
	if r := h.result(1); len(r.Calls) != 2 || r.Calls[0].Success || r.Calls[1].Success {
		t.Fatalf("%+v", r)
	}
	if len(seen) != 2 || !strings.Contains(seen[0], "no such file in workspace") || !strings.Contains(seen[1], "no such directory in workspace") {
		t.Fatalf("missing paths not named: %q", seen)
	}
}

func TestModelProviderTakesAnyModel(t *testing.T) {
	for _, env := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "MISTRAL_API_KEY"} {
		t.Setenv(env, "test-credential")
	}
	for _, c := range []struct {
		model, baseURL string
		ok             bool
	}{
		{"gpt-4o", "", true},
		{"claude-sonnet-4", "", true},
		{"mistral-large-latest", "", true},
		{"qwen3.8-27b", "http://192.168.40.110:8082/v1", true},
		{"/models/qwen3.8-27b-gguf/Qwen3.8-27B-UD-Q4_K_M.gguf", "http://127.0.0.1:8082/v1", true},
		{"some-hosted-model", "https://models.example.invalid/v1", false}, // remote endpoint, no credential
		{"qwen3.8-27b", "", false}, // nothing says where to find it
		{"echo", "", false},
		{"http", "", false},
		{"github-copilot", "", false},
		{"copilot-cli/gpt-4.1", "", false},
		{"gpt-4o", "https://api.githubcopilot.com", false},
		{"claude-sonnet-4", "https://proxy.example.invalid/v1", false},
	} {
		provider, err := modelProvider(turnParams{Model: c.model, BaseURL: c.baseURL})
		if (err == nil && provider != nil) != c.ok {
			t.Errorf("model=%q base=%q: ok=%v err=%v", c.model, c.baseURL, err == nil, err)
		}
	}
	if got := providerFamilies(); !slices.Contains(got, "openai") || !slices.Contains(got, "anthropic") || !slices.Contains(got, "ollama") {
		t.Errorf("provider families: %v", got)
	}
}

func TestBaseURLTransport(t *testing.T) {
	for base, ok := range map[string]bool{
		"https://models.example.invalid/v1": true,
		"http://127.0.0.1:8082/v1":          true,
		"http://localhost:8082/v1":          true,
		"http://[::1]:8082/v1":              true,
		"http://192.168.40.110:8082/v1":     true,
		"http://10.0.0.5/v1":                true,
		"http://8.8.8.8/v1":                 false,
		"http://models.example.invalid/v1":  false,
		"http://user@192.168.40.110/v1":     false,
		"ftp://192.168.40.110/v1":           false,
	} {
		p := params(t.TempDir())
		p.BaseURL = base
		if got := p.valid(hostPolicy{}); got != ok {
			t.Errorf("%s: valid=%v, want %v", base, got, ok)
		}
	}
}
