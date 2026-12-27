package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"git.sharegap.net/cascadia/cascadia-go/board"
	"metiq/internal/agent"
	"metiq/internal/config"
	"metiq/internal/nostr/relaypool"
	"metiq/internal/policy"
	"metiq/internal/store/state"
)

func TestRoleAgentToolPolicy(t *testing.T) {
	for role, want := range map[string][]string{
		"worker":   {"read_file", "write_file", "git_status", "git_diff", "test_run", "git_commit", "git_push_task_branch", "request_merge"},
		"reviewer": {"read_file"}, "foreman": nil, "ops": nil, "clerk": nil,
	} {
		t.Run(role, func(t *testing.T) {
			dir := t.TempDir()
			tools, p, close, err := roleTools(config.RoleAgentConfig{Role: role, Workspace: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer close()
			if len(tools.Definitions()) != len(want) {
				t.Fatal("unexpected advertised tools")
			}
			for _, name := range want {
				if _, ok := tools.Descriptor(name); !ok || p.Evaluate(policy.ToolPolicyRequest{ToolName: name}).Action != policy.ToolPolicyAllow {
					t.Fatalf("missing %s", name)
				}
			}
			if p.Evaluate(policy.ToolPolicyRequest{ToolName: "bash_exec"}).Action != policy.ToolPolicyDeny {
				t.Fatal("policy widened")
			}
			if role == "reviewer" {
				args := map[string]any{"path": filepath.Join(t.TempDir(), "outside")}
				if err := os.WriteFile(args["path"].(string), []byte("outside"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := tools.Execute(t.Context(), agent.ToolCall{Name: "read_file", Args: args}); err == nil {
					t.Fatal("outside read allowed")
				}
			}
		})
	}
}

func TestRoleAgentBoardRelay(t *testing.T) {
	binary := os.Getenv("BOARD_RELAY_BINARY")
	if binary == "" {
		t.Skip("set BOARD_RELAY_BINARY")
	}
	isolateRoleGit(t)
	remote := newRoleGitRemote(t)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	owner, worker1, worker2, foreman, grant := nostr.Generate(), nostr.Generate(), nostr.Generate(), nostr.Generate(), nostr.Generate()
	grantPath := filepath.Join(dir, "grant")
	if err := os.WriteFile(grantPath, []byte(hex.EncodeToString(grant[:])), 0600); err != nil {
		t.Fatal(err)
	}
	metadata := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(metadata, []byte(`{"name":"Role profile test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var port int
	for range 16 {
		candidate := 49152 + rand.IntN(16384)
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", candidate))
		if err == nil {
			_ = l.Close()
			port = candidate
			break
		}
	}
	if port == 0 {
		t.Fatal("could not reserve a high loopback port")
	}
	relay := fmt.Sprintf("ws://127.0.0.1:%d", port)
	proc := exec.CommandContext(ctx, binary)
	proc.Dir = dir
	proc.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, fmt.Sprintf("PORT=%d", port),
		"DB_PATH=" + filepath.Join(dir, "db"), "RELAY_POLICY_PATH=" + filepath.Join(dir, "policy.json"),
		"RELAY_METADATA=" + metadata, "METRICS_ENABLED=false", "BOARD_ENABLED=true",
		"CONFIG_IMPORT_ENV_SEED_AUTHORIZED_BY=" + owner.Public().Hex(), "NIP86_ADMIN_PUBKEYS=" + owner.Public().Hex(),
		"BOARD_OWNER_PUBKEY=" + owner.Public().Hex(), "BOARD_GRANT_SECRET_FILE=" + grantPath}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- proc.Wait(); close(exited) }()
	defer func() { _ = proc.Process.Kill(); <-exited }()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	client := &http.Client{Timeout: time.Second}
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
		if r, err := client.Do(req); err == nil {
			_ = r.Body.Close()
			if r.StatusCode == 200 {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case err := <-exited:
			t.Fatalf("relay exited: %v", err)
		case <-tick.C:
		}
	}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Prompt   string
			Messages []struct {
				Role    string
				Content string
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		answer := `{"report":"worker branch handed off","merge_commit":"` + strings.Repeat("ab", 20) + `"}`
		if r.URL.Path == "/foreman" {
			answer = `{"report":"foreman answer"}`
		} else if strings.Contains(body.Prompt, "needs-triage") {
			answer = `{"report":"worker escalation","escalate":true}`
		} else {
			calls := []agent.ToolCall{
				{ID: "1", Name: "write_file", Args: map[string]any{"path": "result.txt", "content": "worker result"}},
				{ID: "2", Name: "git_commit", Args: map[string]any{"message": "worker result"}},
				{ID: "3", Name: "git_push_task_branch"},
				{ID: "4", Name: "request_merge"},
			}
			n := 0
			for _, m := range body.Messages {
				if m.Role == "tool" {
					n++
				}
			}
			if n < len(calls) {
				_ = json.NewEncoder(w).Encode(map[string]any{"tool_calls": []agent.ToolCall{calls[n]}})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": answer})
	}))
	defer stub.Close()
	emit := relaypool.NewPool()
	defer emit.Close("test ended")
	ownerSigner := keyer.NewPlainKeySigner([32]byte(owner))
	publish := func(ev nostr.Event) {
		t.Helper()
		if err := ownerSigner.SignEvent(ctx, &ev); err != nil {
			t.Fatal(err)
		}
		if err := emit.PublishRelayOnce(ctx, relay, ev).Error; err != nil {
			t.Fatal(err)
		}
	}
	for role, members := range map[string][]nostr.PubKey{"worker": {worker1.Public(), worker2.Public()}, "foreman": {foreman.Public()}} {
		tags := nostr.Tags{{"d", "fleet-role-" + role}}
		for _, pk := range members {
			tags = append(tags, nostr.Tag{"p", pk.Hex()})
		}
		publish(nostr.Event{Kind: board.ListKind, CreatedAt: nostr.Now(), Tags: tags})
	}
	for _, p := range []string{"roles/worker", "roles/foreman", "services/board"} {
		path := filepath.Join(dir, p)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	errs := make(chan error, 3)
	for i, sk := range []nostr.SecretKey{worker1, worker2, foreman} {
		role := "worker"
		c := config.RoleAgentConfig{}
		if i == 2 {
			role = "foreman"
		} else {
			c = cloneRoleGit(t, remote)
		}
		c.Role = role
		c.Board = state.FleetBoardConfig{Relay: relay, RelayPubkey: grant.Public().Hex(), Issuers: []string{owner.Public().Hex()}}
		c.SkillsDir, c.StateDir, c.Model, c.ModelBaseURL = dir, filepath.Join(dir, fmt.Sprintf("agent%d", i)), "http", stub.URL+"/"+role
		data, _ := json.Marshal(c)
		path := c.StateDir + ".json"
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		profile, err := config.LoadRoleAgent(path, true)
		if err != nil {
			t.Fatal(err)
		}
		provider, err := roleProvider(profile, true)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { errs <- runRoleAgent(ctx, profile, keyer.NewPlainKeySigner([32]byte(sk)), provider) })
	}
	sub := emit.SubscribeRelayOnce(ctx, relay, nostr.Filter{Kinds: []nostr.Kind{board.StateKind, board.ClaimKind, nostr.KindComment, nostr.KindStatusClosed}})
	defer sub.Unsub()
	next := func() nostr.Event {
		t.Helper()
		select {
		case e, ok := <-sub.Events:
			if !ok {
				t.Fatal("observer closed")
			}
			return e
		case err := <-errs:
			t.Fatalf("role agent stopped: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return nostr.Event{}
	}
	worker := func(pk nostr.PubKey) bool { return pk == worker1.Public() || pk == worker2.Public() }
	ref := func(id string) string { return "30900:" + owner.Public().Hex() + ":" + id }
	task, _ := board.NewTask(nostr.Now(), "land-it", "land it", []string{"role:worker"}, nil)
	publish(task)
	grants := map[nostr.ID]string{}
	for {
		e := next()
		if board.IsGrant(e) && board.TagValue(e, "a") == ref("land-it") && board.Expiration(e) > e.CreatedAt {
			grants[e.ID] = board.TagValue(e, "p")
		}
		if e.Kind == nostr.KindStatusClosed && board.Reference(e) == ref("land-it") {
			t.Fatal("role worker closed task")
		}
		if e.Kind == nostr.KindComment && board.Reference(e) == ref("land-it") {
			if board.TagValue(e, "outcome") != "reported" || board.TagValue(e, "branch") != "task/land-it" || board.TagValue(e, "commit") == "" {
				t.Fatalf("missing landing record: %v", e.Tags)
			}
			if board.TagValue(e, "commit") != fixtureGit(t, remote, "rev-parse", "refs/heads/task/land-it") {
				t.Fatal("comment commit does not match remote")
			}
			if len(grants) != 1 || !worker(e.PubKey) {
				t.Fatalf("grants=%d or wrong comment author", len(grants))
			}
			for _, holder := range grants {
				if holder != e.PubKey.Hex() {
					t.Fatal("comment author is not the grant holder")
				}
			}
			break
		}
	}
	task, _ = board.NewTask(nostr.Now(), "needs-triage", "needs triage", []string{"role:worker"}, nil)
	publish(task)
	escalated := false
	for {
		e := next()
		if e.Kind == board.ClaimKind && e.PubKey == foreman.Public() {
			t.Fatal("foreman claimed a task")
		}
		if e.Kind == nostr.KindStatusClosed && board.Reference(e) == ref("land-it") {
			t.Fatal("role worker closed task")
		}
		if board.Reference(e) != ref("needs-triage") {
			continue
		}
		if board.IsEscalation(e) && worker(e.PubKey) && board.TagValue(e, "grant") != "" {
			escalated = true
		}
		if e.Kind == nostr.KindComment && e.PubKey == foreman.Public() {
			if !escalated || board.TagValue(e, "grant") != "" || e.Content != "foreman answer" {
				t.Fatal("expected a claim-free answer to worker escalation")
			}
			break
		}
	}
	err := emit.FetchRelay(ctx, relay, nostr.Filter{Kinds: []nostr.Kind{nostr.KindStatusClosed}, Tags: nostr.TagMap{"a": {ref("land-it")}}}, func(nostr.Event) bool {
		t.Error("task must stay open")
		return true
	})
	if err != nil {
		t.Fatal(err)
	}

}
