package channels

// parity_matrix_test.go is the canonical NIP-29 parity acceptance suite: each
// test maps to a row of the implementation brief's "parity verification matrix"
// (swarmstr-zysu). Every row is a decision a reference OpenClaw + openclaw-nostr
// agent makes; Metiq must match it.
//
// Coverage map (row -> assertion here, or the covering test elsewhere):
//   1-7, 10, 11 -> TestParityMatrix_PreflightRows (channels.ResolveNostrGroupPreflight)
//   8, 9        -> TestParityMatrix_PairGuard (BotLoopProtection)
//   12          -> runtime.TestSelectIdentityBoundProfile_RejectsAuthorMismatch
//                  (identity-bound kind:0 import; selectIdentityBoundProfile is
//                  unexported, so it is asserted in its own package)
//   13          -> TestParityMatrix_Echo (EchoSuppressor)
//   14          -> agent.ApplyCommitmentGuard tests (commitment guard lives in
//                  internal/agent; wired via NostrRoomPolicy.CommitmentGuard)
//   15          -> TestParityMatrix_SenderIsBotVerdict (runtime.PeerAgentIndex)
//   16          -> TestParityMatrix_ConcurrentIdentity (identity.Establisher)
//   17          -> TestParityMatrix_QueueOverflow (RoomDispatchQueue)
//   18          -> TestParityMatrix_SeenGatingRetry (RedispatchScheduler) +
//                  TestSettleDispatch_SeenGating
//   R1 should-reply gate, reference: openclaw-nostr 5126df4 -> TestParityMatrix_ShouldReplyGate
//   R3 ACK conversion, reference: openclaw-nostr 5126df4 (default-on; false opts out) -> TestParityMatrix_ACKConversion
//   R4 commitment enforcement, reference: openclaw-nostr 5126df4 -> TestParityMatrix_CommitmentEnforcement
//      (asserts Metiq's live-reference-backed room-policy behavior)
//   R6 task chat-shadow suppression, reference: openclaw-nostr 5126df4 ->
//      TestParityMatrix_TaskEchoSuppression (a chat message restating a
//      same-author typed transition is dropped after one explicitly requested,
//      compact throttled announcement)
//   R5 progress ledger (scheduled moderator review), reference: openclaw-nostr 5126df4
//      -> TestParityMatrix_ProgressLedger
//      (explicit opt-in, single designated moderator, deterministic checks,
//      one compact post only when actionable, silence + throttle defaults).
//      Full decision coverage in progress_ledger_test.go.
//   R2 deterministic single-responder election, reference: ocn-myl ->
//      TestParityMatrix_ResponderElection (identical winner/order on every
//      instance, capability ranking above the hash tie-break, mention bypass,
//      room off-switch) + TestParityMatrix_ResponderTakeover (successor claim
//      fires only when the elected responder stays silent; replies and
//      reactions stand it down). Full decision coverage in
//      responder_election_test.go.

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nostr "fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip29"

	"metiq/internal/nostr/relaypool"
	runtime "metiq/internal/nostr/runtime"
	identity "metiq/internal/session/identity"
	"metiq/internal/store/state"
)

func TestParityMatrix_PreflightRows(t *testing.T) {
	bot := hexKey()
	sender := hexKey()

	// mk returns a base live input for (bot, sender) with the given tweaks.
	type mut func(*NostrPreflightInput)
	build := func(muts ...mut) NostrPreflightInput {
		in := basePreflight(bot, sender)
		for _, m := range muts {
			m(&in)
		}
		return in
	}
	requireMention := func(v bool) mut { return func(in *NostrPreflightInput) { b := v; in.RequireMention = &b } }
	mentionBot := func(in *NostrPreflightInput) { in.Meta.MentionedPubkeys = []string{bot} }
	knownBot := func(in *NostrPreflightInput) { in.SenderIsKnownBot = true; in.SenderIsPeer = true }
	allowBots := func(v NostrAllowBots) mut { return func(in *NostrPreflightInput) { in.AllowBots = v } }
	backfill := func(in *NostrPreflightInput) { in.Meta.DeliveryPhase = DeliveryPhaseBackfill }
	replyToBot := func(in *NostrPreflightInput) { in.Meta.ReplyToSenderPubkey = bot }

	cases := []struct {
		row        int
		name       string
		in         NostrPreflightInput
		wantDrop   bool
		wantReason string
	}{
		{1, "human @mention in requireMention room answers",
			build(requireMention(true), mentionBot), false, ""},
		{2, "human ambient, requireMention -> no_mention",
			build(requireMention(true)), true, DropNoMention},
		{3, "human ambient, requireMention=false -> answer raw",
			build(requireMention(false)), false, ""},
		{4, "known bot ambient, allowBots=mentions -> bot_requires_mention",
			build(requireMention(true), knownBot, allowBots(AllowBotsMentions)), true, DropBotRequiresMention},
		{5, "known bot @mention, allowBots=mentions -> answer",
			build(requireMention(true), knownBot, allowBots(AllowBotsMentions), mentionBot), false, ""},
		{6, "known bot @mention, allowBots=off -> bot_disallowed",
			build(requireMention(true), knownBot, allowBots(AllowBotsOff), mentionBot), true, DropBotDisallowed},
		{7, "unknown sender, allowBots=off -> NOT gated",
			build(requireMention(false), allowBots(AllowBotsOff)), false, ""},
		{10, "backfill bot ambient -> backfill_ambient",
			build(requireMention(false), knownBot, allowBots(AllowBotsAll), backfill), true, DropBackfillAmbient},
		{11, "reply-to-bot from human -> answer (implicit mention)",
			build(requireMention(true), replyToBot), false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := ResolveNostrGroupPreflight(tc.in)
			if r.ShouldDrop != tc.wantDrop {
				t.Fatalf("row %d: ShouldDrop=%v want %v (reason=%q)", tc.row, r.ShouldDrop, tc.wantDrop, r.DropReason)
			}
			if tc.wantReason != "" && r.DropReason != tc.wantReason {
				t.Errorf("row %d: DropReason=%q want %q", tc.row, r.DropReason, tc.wantReason)
			}
		})
	}

	// Row 11 (peer half): reply-to-bot from a PEER suppresses the implicit
	// mention, so an otherwise-unmentioned message drops.
	peer := basePreflight(bot, sender)
	rm := true
	peer.RequireMention = &rm
	peer.SenderIsPeer = true
	peer.Meta.ReplyToSenderPubkey = bot
	if r := ResolveNostrGroupPreflight(peer); !r.ShouldDrop || r.DropReason != DropNoMention {
		t.Errorf("row 11 peer: reply-to-bot from peer should drop no_mention, got drop=%v reason=%q", r.ShouldDrop, r.DropReason)
	}
}

// R1 dedicated should-reply admission gate, reference: openclaw-nostr ocn-e2f.
// Being named as the addressee passes, being discussed in third person drops,
// capability-matched questions pass, and the room off-switch preserves legacy admission.
func TestParityMatrix_ShouldReplyGate(t *testing.T) {
	base := ShouldReplyGateInput{
		Aliases:      []string{"Ada"},
		Capabilities: []string{"code-review"},
		Enabled:      true,
	}
	cases := []struct {
		name    string
		text    string
		outcome ShouldReplyGateOutcome
		reason  ShouldReplyGateReason
	}{
		{"named addressee", "Ada, can you review this?", ShouldReplyPass, ShouldReplyReasonDirectlyAddressed},
		{"talked about", "Is Ada reviewing this?", ShouldReplyDrop, ShouldReplyReasonTalkedAbout},
		{"capability question", "Could someone review this code?", ShouldReplyPass, ShouldReplyReasonCapabilityMatch},
		{"generic question fails quiet", "What do people think?", ShouldReplyDrop, ShouldReplyReasonAmbiguousNoModel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.Text = tc.text
			got := ResolveShouldReplyGate(in, nil)
			if got.Outcome != tc.outcome || got.Reason != tc.reason {
				t.Fatalf("R1 decision = %+v, want outcome=%s reason=%s", got, tc.outcome, tc.reason)
			}
		})
	}
	policy := ResolveNostrRoomPolicy(map[string]any{"shouldReplyGate": false})
	if policy.ShouldReplyGate {
		t.Fatal("R1 shouldReplyGate=false did not preserve legacy admission")
	}
}

// Rows 8 & 9: the pair guard suppresses a runaway bot pair after the budget,
// leaves a distinct pair unaffected, and counts a redelivered event once.
func TestParityMatrix_PairGuard(t *testing.T) {
	clock := newGuardClock()
	guard := NewPairLoopGuard(PairLoopGuardOptions{Now: clock.now})
	blp := NewBotLoopProtection(guard, 0)

	facts := func(sender, eventID string) BotLoopProtectionFacts {
		return BotLoopProtectionFacts{ScopeID: "acct", ConversationID: "room", SenderID: sender, ReceiverID: "me", DefaultEnabled: true, EventID: eventID}
	}

	// Row 8: 20 distinct events pass, the 21st trips the cooldown.
	suppressed := false
	for i := 0; i < 21; i++ {
		if blp.RecordAndCheck(facts("botA", "a"+time.Duration(i).String())).Suppressed {
			suppressed = true
		}
	}
	if !suppressed {
		t.Fatal("row 8: pair should be suppressed after exceeding the budget")
	}
	// A DIFFERENT pair in the same room is unaffected.
	if blp.RecordAndCheck(facts("botB", "b0")).Suppressed {
		t.Error("row 8: a distinct pair must not inherit the cooldown")
	}

	// Row 9: a redelivered event (same id) consumes the budget once.
	guard2 := NewPairLoopGuard(PairLoopGuardOptions{Now: clock.now})
	blp2 := NewBotLoopProtection(guard2, 0)
	for i := 0; i < 5; i++ {
		blp2.RecordAndCheck(facts("botA", "evt-1")) // same event id, redelivered
	}
	snap := guard2.Snapshot()
	if len(snap) != 1 || snap[0].RecentCount != 1 {
		t.Errorf("row 9: redelivered event must count once, snapshot=%+v", snap)
	}
}

// Row 13: an echo reply that restates recent traffic is suppressed.
func TestParityMatrix_Echo(t *testing.T) {
	s, _ := NewEchoSuppressor(EchoSuppressorOptions{})
	s.Observe("room", "The migration completed on all three shards")
	if !s.IsEcho("room", "the migration completed on all three shards!", 0) {
		t.Error("row 13: restated reply should be suppressed as an echo")
	}
	if s.IsEcho("room", "Starting an entirely unrelated new job now", 0) {
		t.Error("row 13: a distinct reply must not be suppressed")
	}
}

// R6 task/TaskFlow chat-shadow suppression, reference: openclaw-nostr
// 5126df4. The typed transition is the source of truth: a chat restatement by the SAME
// author gets exactly one compact throttled announcement per room, further
// restatements are suppressed, other authors and unrelated text pass, and
// taskEchoSuppression follows the room's echoSuppression opt-in by default.
func TestParityMatrix_TaskEchoSuppression(t *testing.T) {
	policy := ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true})
	if !policy.TaskEchoSuppression {
		t.Fatal("R6: echoSuppression=true must default taskEchoSuppression on")
	}
	if ResolveNostrRoomPolicy(map[string]any{"echoSuppression": true, "taskEchoSuppression": false}).TaskEchoSuppression {
		t.Fatal("R6: taskEchoSuppression=false must opt out")
	}

	s, _ := NewEchoSuppressor(EchoSuppressorOptions{})
	author := hexKey()
	s.ObserveTaskTransition(TaskTransitionSummary{
		Author: author, TaskID: "fleet-042", Status: "done", Title: "Rotate the relay credentials",
	})
	shadow := "fleet-042 is done — rotate the relay credentials task finished!"
	if v := s.CheckTaskEcho("room", author, shadow, policy.TaskEchoThreshold); !v.Announce || v.Suppress {
		t.Fatalf("R6: first shadow is the one allowed compact announcement, got %+v", v)
	}
	if v := s.CheckTaskEcho("room", author, shadow, policy.TaskEchoThreshold); !v.Suppress {
		t.Fatalf("R6: repeated shadow must be suppressed, got %+v", v)
	}
	if v := s.CheckTaskEcho("room", hexKey(), shadow, policy.TaskEchoThreshold); v.Suppress || v.Announce {
		t.Fatalf("R6: another author's message is not this transition's shadow, got %+v", v)
	}
	if v := s.CheckTaskEcho("room", author, "Anything else I can pick up from the queue?", policy.TaskEchoThreshold); v.Suppress || v.Announce {
		t.Fatalf("R6: unrelated chat must pass, got %+v", v)
	}

	// Managed TaskFlow announce=false remains typed-only. announce=true uses
	// the same throttle, so a later generated shadow is suppressed.
	flowSuppressor, _ := NewEchoSuppressor(EchoSuppressorOptions{})
	transition := TaskTransitionSummary{Author: author, TaskID: "flow:42", Status: "waiting", Title: "relay approval"}
	var announcements []string
	send := func(_ context.Context, text string) error { announcements = append(announcements, text); return nil }
	if outcome, err := flowSuppressor.RouteTaskFlowTransition(context.Background(), "room", transition, false, "typed", send); err != nil || outcome != TaskFlowTypedOnly || len(announcements) != 0 {
		t.Fatalf("R6: announce=false must stay typed-only: outcome=%s announcements=%v err=%v", outcome, announcements, err)
	}
	if outcome, err := flowSuppressor.RouteTaskFlowTransition(context.Background(), "room", transition, true, "flow 42 waiting", send); err != nil || outcome != TaskFlowAnnouncementSent || len(announcements) != 1 {
		t.Fatalf("R6: explicit announcement must use the shared router: outcome=%s announcements=%v err=%v", outcome, announcements, err)
	}
	if v := flowSuppressor.CheckTaskEcho("room", author, "task flow 42 waiting relay approval", 0); !v.Suppress {
		t.Fatalf("R6: generated shadow must share the explicit announcement throttle: %+v", v)
	}
}

// R3 ACK conversion, reference: ocn-te2. Rooms convert targeted ACKs by
// default; ackAsReaction=false opts out, and substantive text remains chat.
func TestParityMatrix_ACKConversion(t *testing.T) {
	publisher := &channelFakePublisher{results: []relaypool.PublishResult{{RelayURL: "wss://relay.test"}}}
	defaultPolicy := ResolveNostrRoomPolicy(nil)
	ch := &NIP29GroupChannel{
		gad:           nip29.GroupAddress{Relay: "wss://relay.test", ID: "room"},
		keyer:         testKeyer(t),
		publisher:     publisher,
		ackAsReaction: defaultPolicy.AckAsReaction,
	}
	if err := ch.sendReply(context.Background(), "got it!", "target-event", "target-author"); err != nil {
		t.Fatal(err)
	}
	if publisher.event.Kind != nostr.KindReaction || !outHasTag(publisher.event, "e", "target-event") {
		t.Fatalf("R3: pure ACK did not become a target reaction: %#v", publisher.event)
	}
	if err := ch.sendReply(context.Background(), "got it; I will investigate", "target-event", "target-author"); err != nil {
		t.Fatal(err)
	}
	if publisher.event.Kind != nostr.KindSimpleGroupChatMessage {
		t.Fatalf("R3: substantive reply was converted: %#v", publisher.event)
	}
	ch.ackAsReaction = ResolveNostrRoomPolicy(map[string]any{"ackAsReaction": false}).AckAsReaction
	if err := ch.sendReply(context.Background(), "ack", "target-event", "target-author"); err != nil {
		t.Fatal(err)
	}
	if publisher.event.Kind != nostr.KindSimpleGroupChatMessage {
		t.Fatalf("R3: explicit false did not opt out: %#v", publisher.event)
	}
}

// R4 commitment enforcement, reference: openclaw-nostr 5126df4. An
// unbacked/fabricated promise is rewritten while a concrete handle that
// resolves against live room state is durably correlated and preserved.
func TestParityMatrix_CommitmentEnforcement(t *testing.T) {
	publisher := &channelFakePublisher{results: []relaypool.PublishResult{{RelayURL: "wss://relay.test"}}}
	policy := ResolveNostrRoomPolicy(map[string]any{"taskFlows": true})
	if !policy.CommitmentEnforcement || ResolveNostrRoomPolicy(map[string]any{"taskFlows": true, "commitmentEnforcement": false}).CommitmentEnforcement {
		t.Fatal("R4: taskFlows rooms must enforce by default with an explicit opt-out")
	}
	ch := &NIP29GroupChannel{
		gad:                   nip29.GroupAddress{Relay: "wss://relay.test", ID: "room"},
		keyer:                 testKeyer(t),
		publisher:             publisher,
		commitmentEnforcement: policy.CommitmentEnforcement,
	}
	if err := ch.Send(context.Background(), "I'll handle the incident."); err != nil {
		t.Fatal(err)
	}
	if publisher.event.Content != CommitmentEnforcementRewrite {
		t.Fatalf("R4: unbacked commitment posted as-is: %q", publisher.event.Content)
	}
	unregister := RegisterCommitmentBackingResolver(func(_ context.Context, req CommitmentBackingRequest) (CommitmentBackingResolution, error) {
		if len(req.References) == 1 && req.References[0] == "task:incident-1" {
			return CommitmentBackingResolution{LiveReferences: req.References}, nil
		}
		return CommitmentBackingResolution{}, nil
	})
	t.Cleanup(unregister)
	ctx := ContextWithCommitmentBacking(context.Background(), CommitmentBacking{
		RoomKey: "nostr:room:test", TurnID: "turn-1", References: []string{"task:incident-1"},
	})
	const backed = "I'll handle the incident."
	if err := ch.Send(ctx, backed); err != nil {
		t.Fatal(err)
	}
	if publisher.event.Content != backed {
		t.Fatalf("R4: backed commitment was rewritten: %q", publisher.event.Content)
	}
}

// R2 deterministic single-responder election, reference: ocn-myl. Every fleet
// instance computes the SAME election locally from shared inputs (event id +
// text + NIP-51 capability advertisements): identical order everywhere, the
// better capability match ranks above the hash tie-break, name-addressed and
// mention/command traffic bypasses (fully this agent's), and the room
// off-switch preserves legacy every-capable-agent dispatch.
func TestParityMatrix_ResponderElection(t *testing.T) {
	fleet := []ResponderDirectoryEntry{
		{Pubkey: electionAgentA, Capabilities: []string{"deploy", "gateway"}},
		{Pubkey: electionAgentB, Capabilities: []string{"deploy"}},
	}
	gate := electionGatePass()
	evaluate := func(self string, policy NostrRoomPolicy, gate *ShouldReplyGateDecision) *NostrResponderElectionDecision {
		return EvaluateNostrResponderElection(NostrResponderElectionParams{
			Policy: policy, SelfPubkey: self, SelfCapabilities: []string{"deploy"},
			EventID: electionEvent, Text: "can someone deploy the gateway?",
			SenderPubkey: electionHuman, Gate: gate, Directory: fleet,
		})
	}
	policy := ResolveNostrRoomPolicy(nil)

	fromA := evaluate(electionAgentA, policy, gate)
	fromB := evaluate(electionAgentB, policy, gate)
	if fromA == nil || fromB == nil {
		t.Fatal("R2: election must apply to admitted ambient traffic")
	}
	if fromA.ElectedPubkey != fromB.ElectedPubkey || !reflect.DeepEqual(fromA.Order, fromB.Order) {
		t.Fatalf("R2: instances disagree: %v vs %v", fromA.Order, fromB.Order)
	}
	// Capability ranking above the hash tie-break: A matches "deploy" AND
	// "gateway", so A is elected regardless of the event hash.
	if fromA.ElectedPubkey != electionAgentA || fromA.Role != ResponderRoleElected || fromB.Role != ResponderRoleSuccessor {
		t.Fatalf("R2: ranking wrong: fromA=%+v fromB=%+v", fromA, fromB)
	}

	// Mention bypass: explicit mention/command traffic has no gate decision;
	// name-addressed traffic passes the gate with directlyAddressed.
	if evaluate(electionAgentA, policy, nil) != nil {
		t.Fatal("R2: mention/command traffic must bypass the election")
	}
	named := electionGatePass()
	named.Reason = ShouldReplyReasonDirectlyAddressed
	named.Facts.DirectlyAddressed = true
	if evaluate(electionAgentA, policy, named) != nil {
		t.Fatal("R2: name-addressed traffic must bypass the election")
	}

	// Off-switch.
	off := ResolveNostrRoomPolicy(map[string]any{"responderElection": false})
	if evaluate(electionAgentA, off, gate) != nil {
		t.Fatal("R2: responderElection=false must preserve legacy dispatch")
	}
}

// R2 takeover half, reference: ocn-myl. The successor's timer fires only when
// the elected responder stays silent past the window; a reply/thread relation
// to the contested event (or an event-targeted reaction/claim) stands the
// takeover down. Unrelated same-room traffic never cancels.
func TestParityMatrix_ResponderTakeover(t *testing.T) {
	h := newTakeoverHarness(t, 0, nil)
	h.coordinator.Schedule(takeoverPendingFor(electionEvent), 120*time.Second)
	h.timers[0].fn()
	if len(h.fired) != 1 {
		t.Fatal("R2: silent elected responder must trigger the takeover")
	}

	h = newTakeoverHarness(t, 0, nil)
	h.coordinator.Schedule(takeoverPendingFor(electionEvent), 120*time.Second)
	h.coordinator.ObserveRoomMessage(TakeoverRoomMessageFacts{
		RoomKey: electionRoom, SenderPubkey: electionAgentA,
	})
	h.timers[0].fn()
	if len(h.fired) != 1 {
		t.Fatal("R2: unrelated elected-responder traffic must not cancel the takeover")
	}

	h = newTakeoverHarness(t, 0, nil)
	h.coordinator.Schedule(takeoverPendingFor(electionEvent), 120*time.Second)
	h.coordinator.ObserveRoomMessage(TakeoverRoomMessageFacts{
		RoomKey: electionRoom, SenderPubkey: electionAgentA, ReplyToEventID: electionEvent,
	})
	h.timers[0].fn()
	if len(h.fired) != 0 {
		t.Fatal("R2: the elected responder's targeted reply must stand the takeover down")
	}

	h = newTakeoverHarness(t, 0, nil)
	h.coordinator.Schedule(takeoverPendingFor(electionEvent), 120*time.Second)
	h.coordinator.ObserveReaction(TakeoverReactionFacts{
		RoomKey: electionRoom, SenderPubkey: electionAgentC, TargetEventID: electionEvent,
	})
	h.timers[0].fn()
	if len(h.fired) != 0 {
		t.Fatal("R2: another agent's claim reaction must stand the takeover down")
	}
}

// R5 progress ledger, reference: openclaw-nostr ocn-d3u (pending; this asserts
// Metiq's own behavior until the counterpart lands). A scheduled review turn
// answers the Progress Ledger questions deterministically — stale agent
// mentions, open commitments without a backing task, duplicate task claims,
// looping bot pairs — and the ONE designated moderator posts a single compact
// summary only when something is actionable. Silence is the default and posts
// are throttled to one per interval.
func TestParityMatrix_ProgressLedger(t *testing.T) {
	if ResolveNostrRoomPolicy(nil).ProgressLedger {
		t.Fatal("R5: progress ledger must be explicit opt-in (default off)")
	}
	self := hexKey()
	policy := ResolveNostrRoomPolicy(map[string]any{
		"progressLedger":                    true,
		"progressLedgerModerator":           self,
		"progressLedgerIntervalSeconds":     300,
		"progressLedgerPostIntervalSeconds": 900,
	})
	if !policy.ProgressLedgerModeratorFor(self) || policy.ProgressLedgerModeratorFor(hexKey()) {
		t.Fatal("R5: exactly the designated instance moderates the room")
	}

	agent := hexKey()
	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	sched := &ProgressLedgerScheduler{Now: func() time.Time { return now }}
	var posts []string
	run := func(input ProgressLedgerInput) ProgressLedgerRunResult {
		return sched.Run(ProgressLedgerRunParams{
			RoomKey:    "room",
			Policy:     policy,
			SelfPubkey: self,
			Collect:    func() ProgressLedgerInput { return input },
			Post:       func(text string) error { posts = append(posts, text); return nil },
		})
	}

	// Nothing actionable -> the moderator stays silent.
	if r := run(ProgressLedgerInput{}); !r.Ran || r.Posted || len(posts) != 0 {
		t.Fatalf("R5: silence is the default, got %+v", r)
	}

	// Actionable facts across all four deterministic questions -> ONE compact post.
	now = now.Add(policy.ProgressLedgerInterval)
	input := ProgressLedgerInput{
		AgentPubkeys: []string{agent},
		Events: []ProgressLedgerEvent{{
			EventID: "evt-1", Author: hexKey(), CreatedAt: now.Add(-time.Hour),
			MentionedPubkeys: []string{agent},
		}},
		Commitments: []ProgressLedgerCommitment{{ID: "c-1", Text: "I'll migrate the database"}},
		Tasks: []ProgressLedgerTask{
			{TaskID: "fleet-1", Status: "in_progress", Claimants: []string{hexKey()}},
			{TaskID: "fleet-1", Status: "in_progress", Claimants: []string{hexKey()}},
		},
		PairGuard: []PairLoopGuardSnapshotEntry{{Key: "acct|room|a|b", RecentCount: 21, CooldownUntil: now.Add(time.Minute)}},
	}
	r := run(input)
	if !r.Posted || len(posts) != 1 || !strings.HasPrefix(posts[0], "\U0001F4CB Progress ledger: ") || strings.Contains(posts[0], "\n") {
		t.Fatalf("R5: actionable review must post one compact summary, got %+v posts=%v", r, posts)
	}
	if len(r.Findings.StaleMentions) != 1 || len(r.Findings.UnbackedCommitments) != 1 ||
		len(r.Findings.DuplicateClaims) != 1 || len(r.Findings.LoopSignals) != 1 {
		t.Fatalf("R5: all four ledger questions must be answered deterministically: %+v", r.Findings)
	}

	// Still-actionable findings inside the post interval are withheld.
	now = now.Add(policy.ProgressLedgerInterval)
	if r := run(input); !r.Ran || r.Posted || !r.Throttled || len(posts) != 1 {
		t.Fatalf("R5: at most one ledger post per interval, got %+v posts=%v", r, posts)
	}
}

// Row 15: the peer-agent verdict (which drives ctx.SenderIsBot) is a definitive
// bot for a kind:0 bot:true profile, human for a non-bot profile, and unknown
// (never a bot) when no profile is published.
func TestParityMatrix_SenderIsBotVerdict(t *testing.T) {
	botKey := hexKey()
	humanKey := hexKey()
	noProfileKey := hexKey()
	idx, _ := runtime.NewPeerAgentIndex(runtime.PeerAgentIndexOptions{
		FetchProfile: func(pk string) (*runtime.PeerProfileFacts, error) {
			switch pk {
			case botKey:
				return &runtime.PeerProfileFacts{IsBot: true}, nil
			case humanKey:
				return &runtime.PeerProfileFacts{IsBot: false}, nil
			default:
				return nil, nil // no kind:0 published
			}
		},
	})
	defer idx.Close()

	if v := idx.Resolve(botKey); v != runtime.VerdictBot {
		t.Errorf("row 15: bot profile -> %v, want bot", v)
	}
	if v := idx.Resolve(humanKey); v != runtime.VerdictHuman {
		t.Errorf("row 15: human profile -> %v, want human", v)
	}
	if v := idx.Resolve(noProfileKey); v != runtime.VerdictUnknown {
		t.Errorf("row 15: no profile -> %v, want unknown", v)
	}
}

// Row 16: concurrent first-turns for one room key resolve to a single identity.
func TestParityMatrix_ConcurrentIdentity(t *testing.T) {
	store, err := state.NewSessionStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	est := identity.NewEstablisher(store)
	const n = 16
	var wg sync.WaitGroup
	var created int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, c, _ := est.Establish("nostr:room:relay'r1"); c {
				atomic.AddInt32(&created, 1)
			}
		}()
	}
	wg.Wait()
	if created != 1 || len(store.List()) != 1 {
		t.Errorf("row 16: concurrent first-turns must yield one transcript (created=%d entries=%d)", created, len(store.List()))
	}
}

// Row 17: queue overflow load-sheds the newest event and reports it (not retried).
func TestParityMatrix_QueueOverflow(t *testing.T) {
	var dropped int32
	q := NewRoomDispatchQueue(RoomDispatchQueueOptions{
		MaxDepth:   2,
		OnOverflow: func(RoomOverflow) { atomic.AddInt32(&dropped, 1) },
	})
	block := make(chan struct{})
	for i := 0; i < 2; i++ {
		q.Enqueue("room", 9, func() { <-block })
	}
	if q.Enqueue("room", 9, func() { t.Error("shed event must not run") }) {
		t.Error("row 17: overflow enqueue should be load-shed")
	}
	if atomic.LoadInt32(&dropped) != 1 {
		t.Errorf("row 17: overflow should report exactly one drop, got %d", dropped)
	}
	close(block)
	q.Wait()
}

// Row 18: an unconfirmed dispatch is retried on a bounded 30s/2m/5m backoff,
// capped at 3 attempts per process.
func TestParityMatrix_SeenGatingRetry(t *testing.T) {
	sched := &capturingScheduler{}
	r := NewRedispatchScheduler(RedispatchSchedulerOptions{Schedule: sched.schedule})
	key := "room|evt"
	for i, want := range DefaultRedispatchBackoffs {
		d, ok := r.Schedule(key, func() {})
		if !ok || d != want {
			t.Fatalf("row 18: attempt %d = (%v,%v), want (%v,true)", i+1, d, ok, want)
		}
	}
	if _, ok := r.Schedule(key, func() {}); ok || !r.GaveUp(key) {
		t.Error("row 18: retries must be capped at 3 per process")
	}
}
