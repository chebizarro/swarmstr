package tasks

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"git.sharegap.net/cascadia/cascadia-go/board"
	"metiq/internal/nostr/nostrhex"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

type BoardIntakeOptions struct {
	Relay               string
	GrantAuthor         nostr.PubKey
	Issuers             []nostr.PubKey
	Copies, Roles       []string
	SkillsDir, StateDir string
	ClaimUnassigned     bool
	MaxConcurrent       int
	Signer              nostr.Signer
	RunTurn             func(context.Context, BoardTurn) BoardTurnResult
	Logf                func(string, ...any)
}

type BoardTurn struct {
	Task, Grant        nostr.Event
	Escalation         nostr.Event
	View               board.TaskView
	Role, Instructions string
}

type BoardTurnResult struct {
	Reply, Model, Outcome, MergeCommit string
	TaskBranch, TaskCommit             string
}

type boardSession struct{ ctx context.Context }

type boardIntake struct {
	BoardIntakeOptions
	key          nostr.PubKey
	mu           sync.Mutex
	changed      chan struct{}
	events       map[nostr.ID]nostr.Event
	lists        []nostr.Event
	grants       map[string]nostr.Event // observed on the authority, never on copies
	pendingClose map[string]bool        // live close revocation awaiting its status on the authority
	pool         *relaypool.Pool
	authority    *boardSession // non-nil only after all authority subscriptions reach EOSE
}

func RunBoardIntake(ctx context.Context, opts BoardIntakeOptions) error {
	if opts.Signer == nil || opts.RunTurn == nil || opts.StateDir == "" || len(opts.Issuers) == 0 || opts.Relay == "" {
		return fmt.Errorf("board intake requires relay, signer, runner, state directory and issuers")
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	opts.Relay = nostr.NormalizeURL(opts.Relay)
	var copies []string
	for _, url := range opts.Copies {
		url = nostr.NormalizeURL(url)
		if url != "" && url != opts.Relay && !slices.Contains(copies, url) {
			copies = append(copies, url)
		}
	}
	opts.Copies = copies
	if len(opts.Roles) == 0 {
		opts.Roles = []string{"worker"}
	}
	if opts.MaxConcurrent < 1 {
		opts.MaxConcurrent = 1
	}
	key, err := opts.Signer.GetPublicKey(ctx)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(opts.StateDir, 0700); err != nil {
		return err
	}
	b := &boardIntake{BoardIntakeOptions: opts, key: key, changed: make(chan struct{}), events: make(map[nostr.ID]nostr.Event), grants: make(map[string]nostr.Event), pendingClose: make(map[string]bool)}
	b.pool = relaypool.NewPool()
	b.pool.AuthRequiredHandler = b.sign
	defer b.pool.Close("board intake stopped")
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	seen := map[string]bool{}
	for _, url := range append([]string{opts.Relay}, opts.Copies...) {
		url = nostr.NormalizeURL(url)
		if url == "" || seen[url] {
			continue
		}
		seen[url] = true
		wg.Go(func() { b.follow(ctx, url) })
	}
	done := make(chan string, opts.MaxConcurrent)
	running := map[string]bool{}
	type attempt struct {
		relay       *boardSession
		task, grant nostr.ID
		status      nostr.Kind
	}
	attempted := map[string]attempt{}
	for ctx.Err() == nil {
		b.mu.Lock()
		changed, relay := b.changed, b.authority
		events := make([]nostr.Event, 0, len(b.events))
		for _, e := range b.events {
			events = append(events, e)
		}
		lists := slices.Clone(b.lists)
		grants := make(map[string]nostr.Event, len(b.grants))
		for ref, e := range b.grants {
			grants[ref] = e
		}
		pendingClose := maps.Clone(b.pendingClose)
		b.mu.Unlock()
		var expiry nostr.Timestamp
		now := nostr.Now()
		if relay != nil && len(running) < opts.MaxConcurrent {
			for _, owner := range opts.Issuers {
				view := board.Project(events, owner, opts.GrantAuthor, now)
				for _, v := range view.Tasks {
					if v.Expires > now && (expiry == 0 || v.Expires < expiry) {
						expiry = v.Expires
					}
				}
				members := board.Snapshot{Owner: owner, Members: board.RoleMembers(owner, lists)}
				if members.Has(key, "foreman") {
					for _, ref := range view.Escalations {
						task := boardTaskHead(events, lists, ref, owner, opts.GrantAuthor)
						if task.ID == (nostr.ID{}) {
							continue
						}
						for _, escalation := range view.Tasks[ref].OpenEscalations {
							if len(running) >= opts.MaxConcurrent {
								break
							}
							id := escalation.ID.Hex()
							if running[id] {
								continue
							}
							marker := boardMarker(opts.StateDir, opts.GrantAuthor, key, escalation.ID)
							if _, err := os.Stat(marker); !os.IsNotExist(err) {
								continue
							}
							instructions, revision, err := boardSkills(opts.SkillsDir, "foreman", []string{"service:board"})
							if err != nil {
								opts.Logf("board escalation skill: %v", err)
								continue
							}
							if ctx.Err() != nil || relay.ctx.Err() != nil {
								break
							}
							f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
							if err != nil {
								if !os.IsExist(err) {
									opts.Logf("board escalation marker: %v", err)
								}
								continue
							}
							if err := f.Close(); err != nil {
								opts.Logf("board escalation marker: %v", err)
								continue
							}
							running[id] = true
							turn := BoardTurn{Task: task, View: *view.Tasks[ref], Role: "foreman", Escalation: escalation,
								Instructions: instructions + "\n\nAnswer this board escalation in your result. Do not claim the task."}
							wg.Go(func() {
								defer func() { done <- id }()
								result := b.RunTurn(ctx, turn)
								if err := b.record(ctx, owner, ref, turn, revision, result); err != nil && ctx.Err() == nil {
									opts.Logf("board escalation %s: %v", ref, err)
								}
							})
						}
					}
				}
				if !opts.ClaimUnassigned {
					continue
				}
				for _, role := range opts.Roles {
					if role == "foreman" || !members.Has(key, role) {
						continue
					}
					for _, ref := range view.Ready[role] {
						if len(running) >= opts.MaxConcurrent {
							break
						}
						if running[ref] || pendingClose[ref] {
							continue
						}
						task := boardTaskHead(events, lists, ref, owner, opts.GrantAuthor)
						if task.ID == (nostr.ID{}) {
							continue
						}
						prior := grants[ref]
						a := attempt{relay, task.ID, prior.ID, view.Tasks[ref].Status}
						attemptKey := owner.Hex() + "/" + ref
						if a == attempted[attemptKey] {
							continue
						}
						attempted[attemptKey] = a
						marker := boardMarker(opts.StateDir, opts.GrantAuthor, key, task.ID)
						if _, err := os.Stat(marker); !os.IsNotExist(err) {
							if err != nil {
								opts.Logf("board intake marker: %v", err)
							}
							continue
						}
						instructions, revision, err := boardSkills(opts.SkillsDir, role, view.Tasks[ref].Labels)
						if err != nil {
							opts.Logf("board intake skill: %v", err)
							continue
						}
						running[ref] = true
						turn := BoardTurn{Task: task, View: *view.Tasks[ref], Role: role, Instructions: instructions}
						wg.Go(func() {
							defer func() { done <- ref }()
							if err := b.takeTurn(ctx, relay, owner, prior.ID, marker, revision, turn); err != nil && ctx.Err() == nil {
								opts.Logf("board intake %s: %v", ref, err)
							}
						})
					}
				}
			}
		}
		var timer *time.Timer
		var expired <-chan time.Time
		if expiry != 0 {
			timer = time.NewTimer(time.Until(time.Unix(int64(expiry), 0)))
			expired = timer.C
		}
		select {
		case <-ctx.Done():
		case <-changed:
		case <-expired:
		case ref := <-done:
			delete(running, ref)
		}
		if timer != nil {
			timer.Stop()
		}
	}
	return ctx.Err()
}

// Project does not expose revision IDs. Select the revision using the same
// historical membership, admission rule and replaceable ordering as Project.
func boardTaskHead(events, lists []nostr.Event, ref string, owner, relay nostr.PubKey) (head nostr.Event) {
	for _, e := range events {
		if !board.IsTask(e) || e.PubKey == relay || board.Reference(e) != ref || (head.Kind != 0 && !nostr.IsOlder(head, e)) {
			continue
		}
		var history []nostr.Event
		for _, l := range lists {
			if l.CreatedAt <= e.CreatedAt {
				history = append(history, l)
			}
		}
		if why, _ := board.Decide(e, board.Snapshot{Owner: owner, Members: board.RoleMembers(owner, history)}, e.CreatedAt, 0); why == "" {
			head = e
		}
	}
	return
}

func boardMarker(dir string, relay, key nostr.PubKey, revision nostr.ID) string {
	return filepath.Join(dir, fmt.Sprintf("%x.started", sha256.Sum256([]byte(relay.Hex()+key.Hex()+revision.Hex()))))
}

var boardSkillName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
var boardMergeSHA = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

func boardSkills(root, role string, labels []string) (string, string, error) {
	read := func(group, name string) (string, error) {
		if !boardSkillName.MatchString(name) {
			return "", fmt.Errorf("invalid %s skill name", group)
		}
		data, err := os.ReadFile(filepath.Join(root, group, name, "SKILL.md"))
		return string(data), err
	}
	instructions, err := read("roles", role)
	if err != nil {
		return "", "", err
	}
	for _, label := range labels {
		if service, ok := strings.CutPrefix(label, "service:"); ok {
			profile, err := read("services", service)
			if err != nil {
				return "", "", err
			}
			instructions += "\n\n" + profile
			break
		}
	}
	return instructions, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(instructions))), nil
}

func (b *boardIntake) takeTurn(ctx context.Context, relay *boardSession, owner nostr.PubKey, prior nostr.ID, marker, revision string, turn BoardTurn) error {
	ref := board.Reference(turn.Task)
	claim, _ := board.NewClaim(nostr.Now(), ref)
	attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.sign(attempt, &claim); err != nil {
		return err
	}
	if relay.ctx.Err() != nil {
		return fmt.Errorf("board disconnected before claim")
	}
	if result := b.pool.PublishRelayOnce(attempt, b.Relay, claim); result.Error != nil {
		return fmt.Errorf("claim not accepted: %w", result.Error)
	}
	for {
		b.mu.Lock()
		changed, grant := b.changed, b.grants[ref]
		if b.authority != relay || relay.ctx.Err() != nil {
			b.mu.Unlock()
			return fmt.Errorf("board disconnected during claim")
		}
		if b.validGrant(grant, claim, prior) {
			if board.TagValue(grant, "p") != b.key.Hex() {
				b.mu.Unlock()
				return fmt.Errorf("grant names another claimant")
			}
			if attempt.Err() != nil {
				b.mu.Unlock()
				return attempt.Err()
			}
			events := make([]nostr.Event, 0, len(b.events))
			for _, e := range b.events {
				events = append(events, e)
			}
			current := boardTaskHead(events, b.lists, ref, owner, b.GrantAuthor)
			member := board.Snapshot{Owner: owner, Members: board.RoleMembers(owner, b.lists)}
			view := board.Project(events, owner, b.GrantAuthor, nostr.Now()).Tasks[ref]
			if current.ID != turn.Task.ID || !member.Has(b.key, turn.Role) || view == nil || view.Holder != b.key.Hex() {
				b.mu.Unlock()
				return fmt.Errorf("task or claim authority changed before dispatch")
			}
			turn.Grant, turn.View = grant, *view
			f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			b.mu.Unlock()
			if err != nil {
				return err
			}
			if err = f.Close(); err != nil {
				return err
			}
			break
		}
		b.mu.Unlock()
		select {
		case <-attempt.Done():
			return fmt.Errorf("no fresh board grant: %w", attempt.Err())
		case <-relay.ctx.Done():
			return fmt.Errorf("board disconnected during claim")
		case <-changed:
		}
	}
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if board.Expiration(turn.Grant) <= nostr.Now() || relay.ctx.Err() != nil {
		return fmt.Errorf("grant expired or board disconnected before dispatch")
	}
	result := b.RunTurn(ctx, turn)
	return b.record(ctx, owner, ref, turn, revision, result)
}

func (b *boardIntake) validGrant(grant, claim nostr.Event, prior nostr.ID) bool {
	ref := board.Reference(claim)
	return grant.ID != prior && grant.CreatedAt >= claim.CreatedAt && grant.PubKey == b.GrantAuthor &&
		board.IsGrant(grant) && board.ValidAddressTags(grant) && board.TagValue(grant, "a") == ref &&
		board.TagValue(grant, "d") == ref && board.Expiration(grant) > nostr.Now() && grant.CheckID() && grant.VerifySignature()
}

func (b *boardIntake) record(ctx context.Context, owner nostr.PubKey, ref string, turn BoardTurn, revision string, result BoardTurnResult) error {
	if result.Model == "" {
		result.Model = "none"
	}
	at := nostr.Now()
	grantID := ""
	triage := turn.Escalation.ID != (nostr.ID{})
	if triage {
		at = max(at, turn.Escalation.CreatedAt+1)
		if result.Outcome == "escalated" {
			result.Outcome = "reported"
		}
	} else {
		grantID = turn.Grant.ID.Hex()
	}
	comment, err := board.NewTurnComment(at, ref, result.Reply, board.TurnRecord{
		Role: turn.Role, TaskRevision: turn.Task.ID.Hex(), GrantID: grantID,
		SkillRevision: revision, Model: result.Model, Outcome: result.Outcome,
	})
	if err != nil {
		return err
	}
	if result.TaskBranch != "" && result.TaskCommit != "" {
		comment.Tags = append(comment.Tags, nostr.Tag{"branch", result.TaskBranch}, nostr.Tag{"commit", result.TaskCommit})
	}
	if err := b.publishOrdinary(ctx, comment); err != nil {
		return fmt.Errorf("result comment: %w", err)
	}
	if !triage && result.TaskBranch == "" && result.Outcome == "reported" && boardMergeSHA.MatchString(result.MergeCommit) {
		close, _ := board.NewStatus(nostr.Now(), nostr.KindStatusClosed, ref, "Verified merge reported by the task turn.", nostr.Tag{"t", "commit:" + result.MergeCommit})
		b.mu.Lock()
		members := board.RoleMembers(owner, b.lists)
		b.mu.Unlock()
		close.PubKey = b.key
		if why, _ := board.Decide(close, board.Snapshot{Owner: owner, Members: members, Task: turn.Task}, close.CreatedAt, 0); why != "" {
			return fmt.Errorf("close: %s", why)
		}
		if err := b.publishOrdinary(ctx, close); err != nil {
			return fmt.Errorf("close: %w", err)
		}
	}
	return nil
}

func (b *boardIntake) sign(ctx context.Context, e *nostr.Event) error {
	idBefore := *e
	idBefore.PubKey = b.key
	expected := idBefore.GetID()
	if err := b.Signer.SignEvent(ctx, e); err != nil {
		return err
	}
	if e.PubKey != b.key || e.ID != expected || !e.CheckID() || !e.VerifySignature() {
		return fmt.Errorf("invalid board signer response")
	}
	return nil
}

func (b *boardIntake) publishOrdinary(ctx context.Context, e nostr.Event) error {
	if e.Kind == board.ClaimKind {
		return fmt.Errorf("claims cannot be published through ordinary board writes")
	}
	if err := b.sign(ctx, &e); err != nil {
		return err
	}
	var last error
	for _, url := range append([]string{b.Relay}, b.Copies...) {
		write, cancel := context.WithTimeout(ctx, 7*time.Second)
		result := b.pool.PublishRelayOnce(write, url, e)
		cancel()
		if result.Error == nil || (url == b.Relay && result.Acknowledged) {
			return result.Error
		}
		last = result.Error
	}
	return last
}

func (b *boardIntake) signal() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *boardIntake) follow(ctx context.Context, url string) {
	delay := time.Second
	for ctx.Err() == nil {
		if err := b.followOnce(ctx, url, func() { delay = time.Second }); err != nil && ctx.Err() == nil {
			b.Logf("board subscription %s: %v", url, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, time.Minute)
	}
}

func (b *boardIntake) followOnce(ctx context.Context, url string, ready func()) error {
	infoCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	info, _ := nostruntime.RelayInfo(infoCtx, url)
	cancel()
	if info != nil && info.Limitation.AuthRequired && !info.Supports(42) {
		b.Logf("board relay advertises required AUTH without NIP-42 support")
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	session := &boardSession{ctx}
	authority := url == b.Relay
	if authority {
		defer func() {
			stop()
			b.mu.Lock()
			b.authority = nil
			clear(b.pendingClose)
			b.signal()
			b.mu.Unlock()
		}()
	}
	roleIDs := []string{}
	for _, role := range board.Roles() {
		roleIDs = append(roleIDs, board.RoleListID(role))
	}
	sub := b.pool.SubscribeRelayOnce(ctx, url, nostr.Filter{Kinds: append(slices.Clone(board.StatusKinds), board.StateKind, nostr.KindComment)})
	lists := b.pool.SubscribeRelayOnce(ctx, url, nostr.Filter{Kinds: []nostr.Kind{board.ListKind}, Authors: b.Issuers, Tags: nostr.TagMap{"d": roleIDs}})
	defer sub.Unsub()
	defer lists.Unsub()
	eose, listEOSE := sub.EndOfStoredEvents, lists.EndOfStoredEvents
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case reason := <-sub.ClosedReason:
			return fmt.Errorf("board stream closed: %s", reason)
		case reason := <-lists.ClosedReason:
			return fmt.Errorf("role stream closed: %s", reason)
		case e, ok := <-sub.Events:
			if !ok {
				return fmt.Errorf("board event stream closed")
			}
			b.ingest(e, authority, eose == nil)
		case e, ok := <-lists.Events:
			if !ok {
				return fmt.Errorf("role stream closed")
			}
			b.ingest(e, authority, false)
		case <-eose:
			eose = nil
		case <-listEOSE:
			listEOSE = nil
		}
		if eose == nil && listEOSE == nil {
			ready()
			if authority {
				b.mu.Lock()
				if b.authority != session {
					b.authority = session
					b.signal()
				}
				b.mu.Unlock()
			}
		}
	}
}

func (b *boardIntake) ingest(e nostr.Event, authority, live bool) {
	if e.CreatedAt > nostr.Now()+60 || !e.CheckID() || !e.VerifySignature() {
		return
	}
	role := board.RoleList(e)
	ref := board.Reference(e)
	grant := board.IsGrant(e)
	if role != "" {
		if !slices.Contains(b.Issuers, e.PubKey) {
			return
		}
	} else if grant {
		ref = board.TagValue(e, "d")
		_, _, refOK := board.ParseAddress(ref)
		_, holderErr := nostrhex.PubKey(board.TagValue(e, "p"))
		if !refOK || holderErr != nil || e.PubKey != b.GrantAuthor || !board.ValidAddressTags(e) ||
			board.TagValue(e, "a") != ref || board.Expiration(e) <= 0 {
			return
		}
	} else if ref == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	if _, ok := b.events[e.ID]; !ok {
		b.events[e.ID] = e
		if role != "" {
			b.lists = append(b.lists, e)
		}
		changed = true
	}
	if grant && authority {
		if previous, ok := b.grants[ref]; !ok || nostr.IsOlder(previous, e) {
			b.grants[ref] = e
			// A close revokes its grant before broadcasting the status. A
			// natural expiry, in contrast, leaves the original grant intact.
			if live && board.Expiration(e) <= e.CreatedAt {
				b.pendingClose[ref] = true
			} else {
				delete(b.pendingClose, ref)
			}
			changed = true
		}
	}
	if authority && board.IsTerminal(e.Kind) && b.pendingClose[ref] {
		delete(b.pendingClose, ref)
		changed = true
	}
	if changed {
		b.signal()
	}
}
