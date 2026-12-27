package tasks

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/keyer"
	"git.sharegap.net/cascadia/cascadia-go/board"
	"github.com/coder/websocket"
	"metiq/internal/nostr/relaypool"
)

func boardTestKey() *keyer.KeySigner {
	k := keyer.NewPlainKeySigner(nostr.Generate())
	return &k
}

func boardPK(k nostr.Signer) nostr.PubKey {
	pk, _ := k.GetPublicKey(context.Background())
	return pk
}

func TestBoardGrantFreshness(t *testing.T) {
	owner, worker, relay, stranger := boardTestKey(), boardTestKey(), boardTestKey(), boardTestKey()
	now := nostr.Now()
	task, _ := board.NewTask(now, "grant-test", "", nil, nil)
	_ = owner.SignEvent(t.Context(), &task)
	claim, _ := board.NewClaim(now, board.Reference(task))
	_ = worker.SignEvent(t.Context(), &claim)
	reason, g := board.Decide(claim, board.Snapshot{Owner: boardPK(owner), Task: task, Members: map[nostr.PubKey]map[string]bool{boardPK(worker): {"worker": true}}}, now, 60)
	if g == nil {
		t.Fatal(reason)
	}
	_ = relay.SignEvent(t.Context(), g)
	b := boardIntake{BoardIntakeOptions: BoardIntakeOptions{GrantAuthor: boardPK(relay)}}
	if !b.validGrant(*g, claim, nostr.ID{}) {
		t.Fatal("fresh grant rejected")
	}
	if b.validGrant(*g, claim, g.ID) {
		t.Fatal("replayed grant accepted")
	}
	stale := *g
	stale.CreatedAt--
	_ = relay.SignEvent(t.Context(), &stale)
	if b.validGrant(stale, claim, nostr.ID{}) {
		t.Fatal("pre-claim grant accepted")
	}
	forged := *g
	_ = stranger.SignEvent(t.Context(), &forged)
	if b.validGrant(forged, claim, nostr.ID{}) {
		t.Fatal("wrong signer accepted")
	}
}

// boardTestOKRelay executes the write-side WebSocket exchange only. A nil
// acknowledgment simulates losing the connection after receiving the event.
func boardTestOKRelay(t *testing.T, accept *bool) (string, <-chan nostr.Event) {
	t.Helper()
	seen := make(chan nostr.Event, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, frame, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var elements []json.RawMessage
		var evt nostr.Event
		if json.Unmarshal(frame, &elements) != nil || len(elements) != 2 || string(elements[0]) != `"EVENT"` || json.Unmarshal(elements[1], &evt) != nil {
			return
		}
		seen <- evt
		if accept != nil {
			response, _ := json.Marshal([]any{"OK", evt.ID.Hex(), *accept, "test acknowledgment"})
			if conn.Write(r.Context(), websocket.MessageText, response) == nil {
				// Leave the connection open until the client has processed the OK.
				_, _, _ = conn.Read(r.Context())
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), seen
}

func TestBoardFallbackUsesExactSignedEvent(t *testing.T) {
	yes, no := true, false
	copyURL, copyEvents := boardTestOKRelay(t, &yes)
	lostURL, originals := boardTestOKRelay(t, nil)
	refusalURL, refused := boardTestOKRelay(t, &no)
	signer := boardTestKey()
	pk := boardPK(signer)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool := relaypool.NewPool()
	defer pool.Close("test")
	b := boardIntake{pool: pool, key: pk, BoardIntakeOptions: BoardIntakeOptions{Relay: lostURL, Copies: []string{copyURL}, Signer: signer}}
	ref := "30900:" + pk.Hex() + ":fallback"
	comment, _ := board.NewComment(nostr.Now(), ref, "report")
	if err := b.publishOrdinary(ctx, comment); err != nil {
		t.Fatal(err)
	}
	first, second := <-originals, <-copyEvents
	if first.ID != second.ID || first.Sig != second.Sig || !second.CheckID() || !second.VerifySignature() {
		t.Fatal("copy did not receive the original signed event")
	}
	b.Relay = refusalURL
	if err := b.publishOrdinary(ctx, comment); err == nil || !strings.Contains(err.Error(), "test acknowledgment") {
		t.Fatalf("explicit refusal did not stop fallback: %v", err)
	}
	<-refused
	claim, _ := board.NewClaim(nostr.Now(), ref)
	if err := b.publishOrdinary(ctx, claim); err == nil {
		t.Fatal("claim allowed on ordinary write path")
	}
	select {
	case <-copyEvents:
		t.Fatal("explicitly refused event or claim went to copy")
	default:
	}
}

func TestBoardGrantCannotOverrideRefusedOK(t *testing.T) {
	no, yes := false, true
	for _, test := range []struct {
		name        string
		accept      *bool
		wrongHolder bool
	}{
		{"refused with matching grant", &no, false},
		{"accepted with grant to someone else", &yes, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			url, _ := boardTestOKRelay(t, test.accept)
			owner, worker, relayKey := boardTestKey(), boardTestKey(), boardTestKey()
			var turnStarted bool
			b := boardIntake{key: boardPK(worker), changed: make(chan struct{}), grants: make(map[string]nostr.Event), BoardIntakeOptions: BoardIntakeOptions{
				GrantAuthor: boardPK(relayKey), Signer: worker, RunTurn: func(context.Context, BoardTurn) BoardTurnResult { turnStarted = true; return BoardTurnResult{} },
			}}
			b.pool = relaypool.NewPool()
			defer b.pool.Close("test")
			b.Relay = url
			relay := &boardSession{ctx}
			b.authority = relay
			task, _ := board.NewTask(nostr.Now(), "gate", "", nil, nil)
			_ = owner.SignEvent(ctx, &task)
			ref := board.Reference(task)
			at := nostr.Now() + 1
			holder := b.key
			if test.wrongHolder {
				holder = boardPK(owner)
			}
			claim, _ := board.NewClaim(at, ref)
			claim.PubKey = holder
			_, g := board.Decide(claim, board.Snapshot{Owner: holder, Task: task}, at, 30)
			if g == nil {
				t.Fatal("could not construct fixture grant")
			}
			_ = relayKey.SignEvent(ctx, g)
			b.grants[ref] = *g
			err := b.takeTurn(ctx, relay, boardPK(owner), nostr.ID{}, filepath.Join(t.TempDir(), "marker"), "rev", BoardTurn{Task: task, Role: "worker"})
			if err == nil || turnStarted {
				t.Fatalf("turn escaped grant and acknowledgment gate: %v", err)
			}
			if test.wrongHolder && !strings.Contains(err.Error(), "another claimant") {
				t.Fatal(err)
			}
			if !test.wrongHolder && !strings.Contains(err.Error(), "claim not accepted") {
				t.Fatal(err)
			}
		})
	}
}

func TestBoardSkillPath(t *testing.T) {
	dir := boardTestSkills(t)
	instructions, rev, err := boardSkills(dir, "ops", []string{"service:demo"})
	if err != nil || instructions != "Ops instructions\n\nDemo profile" || !strings.HasPrefix(rev, "sha256:") {
		t.Fatalf("unexpected skill load: %q %q %v", instructions, rev, err)
	}
	if _, _, err = boardSkills(dir, "ops", []string{"service:../demo"}); err == nil {
		t.Fatal("traversal accepted")
	}
}

func boardTestSkills(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for path, text := range map[string]string{"roles/ops": "Ops instructions", "services/demo": "Demo profile"} {
		d := filepath.Join(dir, path)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "SKILL.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type boardTestBarrier struct {
	nostr.Signer
	wait func(context.Context) error
}

func (s boardTestBarrier) SignEvent(ctx context.Context, e *nostr.Event) error {
	if e.Kind == board.ClaimKind {
		if err := s.wait(ctx); err != nil {
			return err
		}
	}
	return s.Signer.SignEvent(ctx, e)
}

func TestBoardIntakeRelayRace(t *testing.T) {
	binary := os.Getenv("BOARD_RELAY_BINARY")
	if binary == "" {
		t.Skip("set BOARD_RELAY_BINARY to the board relay binary")
	}
	dir, err := os.MkdirTemp(".", ".board-scenario-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner := boardTestKey()
	workers := []*keyer.KeySigner{boardTestKey(), boardTestKey()}
	secret := nostr.Generate()
	grantKey := nostr.GetPublicKey(secret)
	path := filepath.Join(dir, "relay.key")
	if err = os.WriteFile(path, []byte(hex.EncodeToString(secret[:])), 0600); err != nil {
		t.Fatal(err)
	}
	// Only the throwaway relay consumes this throwaway key file.
	metadata := filepath.Join(dir, "metadata.json")
	if err = os.WriteFile(metadata, []byte(`{"name":"throwaway Metiq board"}`), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	if port < 1024 || port == 10547 {
		t.Fatal("invalid test port")
	}
	url := fmt.Sprintf("ws://127.0.0.1:%d", port)
	proc := exec.CommandContext(ctx, binary)
	proc.Dir = dir
	proc.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, fmt.Sprintf("PORT=%d", port),
		"DB_PATH=" + filepath.Join(dir, "db"), "RELAY_POLICY_PATH=" + filepath.Join(dir, "policy.json"),
		"RELAY_METADATA=" + metadata, "METRICS_ENABLED=false", "METRICS_LISTEN=",
		"CONFIG_IMPORT_ENV_SEED_AUTHORIZED_BY=" + boardPK(owner).Hex(), "NIP86_ADMIN_PUBKEYS=" + boardPK(owner).Hex(),
		"BOARD_ENABLED=true", "BOARD_OWNER_PUBKEY=" + boardPK(owner).Hex(), "BOARD_GRANT_SECRET_FILE=" + path, "BOARD_GRANT_TTL=30s"}
	if err = proc.Start(); err != nil {
		t.Fatal(err)
	}
	exit := make(chan error, 1)
	go func() { exit <- proc.Wait(); close(exit) }()
	defer func() { _ = proc.Process.Kill(); <-exit }()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	health := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	client := &http.Client{Timeout: time.Second}
healthCheck:
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, health, nil)
		if res, e := client.Do(req); e == nil {
			_ = res.Body.Close()
			if res.StatusCode == 200 {
				break healthCheck
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case e := <-exit:
			t.Fatalf("relay exited: %v", e)
		case <-ticker.C:
		}
	}
	author := relaypool.NewPool()
	defer author.Close("test")
	list := nostr.Event{Kind: board.ListKind, CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", "fleet-role-ops"}, {"p", boardPK(workers[0]).Hex()}, {"p", boardPK(workers[1]).Hex()}}}
	task, _ := board.NewTask(nostr.Now(), "race", "Race task", []string{"role:ops", "service:demo"}, nil)
	for _, e := range []*nostr.Event{&list, &task} {
		if err = owner.SignEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		if err = author.PublishRelayOnce(ctx, url, *e).Error; err != nil {
			t.Fatal(err)
		}
	}
	sub := author.SubscribeRelayOnce(ctx, url, nostr.Filter{Kinds: []nostr.Kind{nostr.KindComment, nostr.KindStatusClosed}})
	defer sub.Unsub()
	skills := boardTestSkills(t)
	var n atomic.Int32
	release := make(chan struct{})
	wait := func(ctx context.Context) error {
		if n.Add(1) == 2 {
			close(release)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	turns := make(chan BoardTurn, 2)
	refusal := make(chan string, 2)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	// Use a full synthetic merge ID, not a key or a live Git object.
	commit := strings.Repeat("ab", 20)
	for i, k := range workers {
		stateDir := filepath.Join(dir, fmt.Sprintf("intake-%d", i))
		wg.Go(func() {
			_ = RunBoardIntake(ctx, BoardIntakeOptions{
				Relay: url, Issuers: []nostr.PubKey{boardPK(owner)}, GrantAuthor: grantKey, Roles: []string{"ops"}, ClaimUnassigned: true,
				SkillsDir: skills, StateDir: stateDir, Signer: boardTestBarrier{k, wait},
				Logf: func(format string, args ...any) {
					msg := fmt.Sprintf(format, args...)
					if strings.Contains(msg, "claim not accepted") {
						refusal <- msg
					}
				},
				RunTurn: func(_ context.Context, turn BoardTurn) BoardTurnResult {
					turns <- turn
					return BoardTurnResult{Reply: "Verified result", Model: "test/model", Outcome: "reported", MergeCommit: commit}
				},
			})
		})
	}
	var comment, closed nostr.Event
	for comment.Kind == 0 || closed.Kind == 0 {
		select {
		case <-ctx.Done():
			t.Fatalf("missing result or close: %v", ctx.Err())
		case e, ok := <-sub.Events:
			if !ok {
				t.Fatal("observer closed")
			}
			if board.Reference(e) != board.Reference(task) {
				continue
			}
			if e.Kind == nostr.KindComment {
				comment = e
			} else {
				closed = e
			}
		}
	}
	select {
	case <-ctx.Done():
		t.Fatal("no refused claimant")
	case <-refusal:
	}
	triage, _ := board.NewTask(nostr.Now(), "triage", "Triage task", nil, nil)
	if err := owner.SignEvent(ctx, &triage); err != nil {
		t.Fatal(err)
	}
	request, _ := board.NewEscalation(nostr.Now(), board.Reference(triage), "Need triage")
	if err := workers[0].SignEvent(ctx, &request); err != nil {
		t.Fatal(err)
	}
	for _, event := range []nostr.Event{triage, request} {
		if err := author.PublishRelayOnce(ctx, url, event).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, skill := range [][]string{{"roles", "foreman", "Foreman instructions"}, {"services", "board", "Board profile"}} {
		folder := filepath.Join(skills, skill[0], skill[1])
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte(skill[2]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	foremanTurns := make(chan BoardTurn, 2)
	var foremanClaims atomic.Int32
	wg.Go(func() {
		_ = RunBoardIntake(ctx, BoardIntakeOptions{
			Relay: url, Issuers: []nostr.PubKey{boardPK(owner)}, GrantAuthor: grantKey,
			Roles: []string{"foreman"}, SkillsDir: skills, StateDir: filepath.Join(dir, "foreman"),
			Signer: boardTestBarrier{owner, func(context.Context) error { foremanClaims.Add(1); return nil }},
			RunTurn: func(_ context.Context, turn BoardTurn) BoardTurnResult {
				foremanTurns <- turn
				return BoardTurnResult{Reply: "Triaged", Outcome: "reported"}
			},
		})
	})
	for {
		select {
		case <-ctx.Done():
			t.Fatal("no foreman answer")
		case e := <-sub.Events:
			if board.Reference(e) != board.Reference(triage) || e.Content != "Triaged" {
				continue
			}
			if e.PubKey != boardPK(owner) || board.TagValue(e, "role") != "foreman" || board.TagValue(e, "grant") != "" {
				t.Fatal("answer did not carry claim-free foreman metadata")
			}
			state := board.Project([]nostr.Event{list, triage, request, e}, boardPK(owner), grantKey, nostr.Now())
			if len(state.Escalations) != 0 || len(foremanTurns) != 1 || foremanClaims.Load() != 0 {
				t.Fatal("foreman answer did not clear escalation without claiming")
			}
			turn := <-foremanTurns
			if turn.Escalation.ID != request.ID || turn.Grant.Kind != 0 || !strings.Contains(turn.Instructions, "Foreman instructions\n\nBoard profile") {
				t.Fatal("wrong foreman turn inputs")
			}
		}
		break
	}

	cancel()
	wg.Wait()
	if n.Load() != 2 || len(turns) != 1 {
		t.Fatalf("claims=%d turns=%d", n.Load(), len(turns))
	}
	turn := <-turns
	if turn.Instructions != "Ops instructions\n\nDemo profile" || board.TagValue(turn.Grant, "p") != comment.PubKey.Hex() || closed.PubKey != comment.PubKey {
		t.Fatal("turn did not carry the winning grant and skills")
	}
	expected := map[string]string{"role": "ops", "task-revision": task.ID.Hex(), "grant": turn.Grant.ID.Hex(), "model": "test/model", "outcome": "reported"}
	for tag, value := range expected {
		if board.TagValue(comment, tag) != value {
			t.Errorf("wrong %s tag", tag)
		}
	}
	if comment.Content != "Verified result" || !strings.HasPrefix(board.TagValue(comment, "skill-revision"), "sha256:") || board.TagValue(closed, "t") != "commit:"+commit {
		t.Fatal("wrong result or merge evidence")
	}
}

func TestBoardCloseRevocationWaitsForAuthorityStatus(t *testing.T) {
	owner, relay := boardTestKey(), boardTestKey()
	ref := "30900:" + boardPK(owner).Hex() + ":race"
	b := &boardIntake{
		BoardIntakeOptions: BoardIntakeOptions{GrantAuthor: boardPK(relay)},
		changed:            make(chan struct{}), events: map[nostr.ID]nostr.Event{},
		grants: map[string]nostr.Event{}, pendingClose: map[string]bool{},
	}
	now := nostr.Now()
	grant := nostr.Event{Kind: board.StateKind, CreatedAt: now, Tags: nostr.Tags{
		{"domain", "manifest"}, {"schema", board.GrantSchema}, {"d", ref}, {"a", ref},
		{"p", boardPK(owner).Hex()}, {"expiration", fmt.Sprint(now + 30)},
	}}
	sign := func(signer nostr.Signer, event *nostr.Event) {
		t.Helper()
		if err := signer.SignEvent(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	sign(relay, &grant)
	b.ingest(grant, true, true)
	if b.pendingClose[ref] {
		t.Fatal("normal grant must remain eligible after natural expiry")
	}
	release := grant
	release.CreatedAt++
	release.Tags = slices.Clone(grant.Tags)
	release.Tags[len(release.Tags)-1] = nostr.Tag{"expiration", fmt.Sprint(now)}
	sign(relay, &release)
	b.ingest(release, true, true)
	if !b.pendingClose[ref] {
		t.Fatal("revocation before status must defer claims")
	}
	closed, _ := board.NewStatus(now, nostr.KindStatusClosed, ref, "")
	sign(owner, &closed)
	b.ingest(closed, false, true)
	if !b.pendingClose[ref] {
		t.Fatal("copy must not release authority barrier")
	}
	b.ingest(closed, true, true)
	if b.pendingClose[ref] {
		t.Fatal("authority close must release barrier for a later reopen")
	}
}
