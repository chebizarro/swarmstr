package memory

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"

	"metiq/internal/nostr/nipae"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

type syncTestKeys struct {
	MemoryKeyHolder
	derives, signs int
	unsupported    bool
}

func (k *syncTestKeys) Derive(ctx context.Context, owner nostr.PubKey, slug string) (string, error) {
	k.derives++
	if k.unsupported {
		return "", nipae.ErrDerivationUnavailable
	}
	return k.MemoryKeyHolder.Derive(ctx, owner, slug)
}
func (k *syncTestKeys) Sign(ctx context.Context, e *nostr.Event) error {
	k.signs++
	return k.MemoryKeyHolder.Sign(ctx, e)
}

func syncFixture(t *testing.T, store SyncObjectStore) (*MemorySyncCodec, *syncTestKeys, SyncRecordInput) {
	t.Helper()
	agent, owner := nostr.SecretKey{31: 1}, nostr.SecretKey{31: 2}
	keys := &syncTestKeys{MemoryKeyHolder: nipae.NewLocalKeyHolder(agent)}
	c := &MemorySyncCodec{Space: MemorySpace{agent.Public(), owner.Public()}, Keys: keys, Objects: store, LocalAgentID: "private local agent"}
	binding, err := c.ResolvePartition(SyncPartition{Scope: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	r := MemoryRecord{ID: "private-local-R", LineageID: "private-local-L", PartitionKey: binding, Scope: "agent",
		Type: "fact", Text: "replicated text", OriginClass: MemoryOriginOwner, SessionKind: MemorySessionInteractive,
		Source: MemorySource{FilePath: "/private/local/path", SessionID: "private-session"}, Metadata: map[string]any{"approved": true, "private": "private metadata"}}
	l := MemoryLineage{ID: r.LineageID, PartitionKey: binding, HeadRecordID: r.ID, Pinned: true}
	return c, keys, SyncRecordInput{Record: r, Lineage: l}
}

func runSyncEnvelopeContract(t *testing.T, store SyncObjectStore) {
	t.Helper()
	ctx := context.Background()
	c, k, in := syncFixture(t, store)
	now := time.Unix(1800000000, 0)
	head, err := c.BuildHead(ctx, in, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !exactSyncTags(head.Tags, syncHeadTags(head.Tags[0][1], c.Space.Owner)) || head.Kind != cascadia.NIPAE_AGENT_ENGRAM {
		t.Fatalf("head envelope: %+v", head)
	}
	next, err := c.BuildHead(ctx, in, now, &head)
	if err != nil || next.CreatedAt != head.CreatedAt+1 || k.derives != 1 {
		t.Fatalf("head ordering / cache: %v, derived %d times", err, k.derives)
	}
	h, err := c.DecodeHead(ctx, head, now)
	if err != nil || !h.Verified || h.Value == nil || *h.Value != in.Record.Text {
		t.Fatalf("decode: %+v %v", h, err)
	}
	l, v, err := c.MapEligibleHead(ctx, h, SyncLocalState{})
	if err != nil || l.LocalID != in.Lineage.ID || v.LocalID != in.Record.ID || l.Address != h.Address {
		t.Fatalf("local echo: %+v %+v %v", l, v, err)
	}

	r := in
	r.Lineage.Pinned = false
	r.Record.Pinned = true // A version pin must never act as a lineage pin.
	if _, err := c.BuildHead(ctx, r, now, nil); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("stale version pin or untrusted approval accepted: %v", err)
	}
	later := now.Add(time.Minute)
	unpinEvent, err := c.BuildLineageLog(ctx, SyncLogInput{ID: "unpin", CreatedAt: now.Add(time.Second)}, r, later, &head)
	if err != nil {
		t.Fatal(err)
	}
	oldPinEvent, err := c.BuildLineageLog(ctx, SyncLogInput{ID: "older pin", CreatedAt: now}, in, later.Add(time.Second), &head)
	if err != nil {
		t.Fatal(err)
	}
	unpinLog, err := c.DecodeLog(ctx, unpinEvent, later)
	if err != nil {
		t.Fatal(err)
	}
	oldPinLog, err := c.DecodeLog(ctx, oldPinEvent, later)
	if err != nil {
		t.Fatal(err)
	}
	unpin, _ := unpinLog.Pin()
	oldPin, _ := oldPinLog.Pin()
	if _, err := c.EligibleHead(h, SyncLocalState{}, unpin, oldPin); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("signing delay reordered pin: %v", err)
	}
	dirty := in
	dirty.Record.Metadata = map[string]any{"transient": " YeS "}
	if _, err := c.BuildHead(ctx, dirty, now, nil); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("yes exclusion lost: %v", err)
	}
	rawHead, _ := json.Marshal(h.Record)
	ambiguous := strings.Replace(string(rawHead), `"tainted":false`, `"tainted":false,"TAINTED":true`, 1)
	var decoded SyncRecordBody
	if err := decodeSyncRecord([]byte(ambiguous), &decoded); err == nil {
		t.Fatal("accepted ambiguous safety field")
	}

	r.OperatorApproved = true
	if _, err := c.BuildHead(ctx, r, now, nil); err != nil {
		t.Fatal(err)
	}
	r.Record.RecalledContent = true
	if _, err := c.BuildHead(ctx, r, now, nil); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("recalled content accepted: %v", err)
	}

	r = in
	r.Record.Metadata = map[string]any{"durable_import": true}
	if _, err := c.BuildHead(ctx, r, now, nil); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("Markdown import promoted itself: %v", err)
	}
	r = in
	r.Record.SupersededBy = "other private local ID"
	r.Lineage.HeadRecordID = r.Record.SupersededBy
	log, err := c.BuildVersionLog(ctx, SyncLogInput{ID: "local operation key", CreatedAt: now}, r, now)
	if err != nil {
		t.Fatal(err)
	}
	if !exactSyncTags(log.Tags, syncLogTags(c.Space.Owner)) || log.Kind != cascadia.NIP78_APP_DATA_REGULAR {
		t.Fatalf("log envelope: %+v", log)
	}
	k2 := &syncTestKeys{MemoryKeyHolder: k.MemoryKeyHolder}
	restarted := &MemorySyncCodec{Space: c.Space, Keys: k2, Objects: store, LocalAgentID: c.LocalAgentID}
	retry, err := restarted.BuildVersionLog(ctx, SyncLogInput{ID: "local operation key", CreatedAt: now}, r, now.Add(time.Second))
	if err != nil || retry.ID != log.ID || k2.signs != 0 {
		t.Fatalf("retry did not return stored signature: %v signs=%d", err, k2.signs)
	}
	changed := r
	changed.Record.Text = "changed under same operation"
	if _, err := restarted.BuildVersionLog(ctx, SyncLogInput{ID: "local operation key", CreatedAt: now}, changed, now); err == nil {
		t.Fatal("mutable log accepted")
	}
	op, err := c.DecodeLog(ctx, log, now)
	if err != nil {
		t.Fatal(err)
	}
	if op.Operation.ObjectID != v.ObjectID || !syncUUID(op.Operation.OperationID) || op.Operation.Kind != "version" {
		t.Fatalf("wrong wire IDs: %+v", op)
	}
	if _, err := c.EligibleLog(ctx, op, SyncLocalState{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EligibleLog(ctx, op, SyncLocalState{Denied: true}, nil); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("denied log accepted: %v", err)
	}

	for _, e := range []nostr.Event{head, log} {
		plain, err := k.Decrypt(ctx, c.Space.Owner, e.Content)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"private-local", "private local", "private-session", "/private/local/path", "private metadata", "local operation key", "mg1:"} {
			if strings.Contains(plain, leak) {
				t.Fatalf("wire leaked %q: %s", leak, plain)
			}
		}
	}

	for _, change := range []func(*nostr.Event){
		func(e *nostr.Event) { e.Tags = append(e.Tags, nostr.Tag{cascadia.TagD, strings.Repeat("0", 64)}) },
		func(e *nostr.Event) { e.Tags[0][1] = strings.Repeat("0", 64) },
		func(e *nostr.Event) { e.CreatedAt = nostr.Timestamp(now.Add(11 * time.Minute).Unix()) },
	} {
		e := head
		e.Tags = make(nostr.Tags, len(head.Tags))
		for i, t := range head.Tags {
			e.Tags[i] = append(nostr.Tag{}, t...)
		}
		change(&e)
		if err := k.Sign(ctx, &e); err != nil {
			t.Fatal(err)
		}
		if _, err := c.DecodeHead(ctx, e, now); err == nil {
			t.Fatal("accepted invalid signed head")
		}
	}

	readOnly := &MemorySyncCodec{Space: c.Space, Keys: &syncTestKeys{MemoryKeyHolder: k.MemoryKeyHolder, unsupported: true}, Objects: store, LocalAgentID: c.LocalAgentID}
	held, err := readOnly.DecodeHead(ctx, head, now)
	if err != nil || held.Verified {
		t.Fatalf("head not held unverified: %+v, %v", held, err)
	}
	if _, err := readOnly.EligibleHead(held, SyncLocalState{}); !errors.Is(err, ErrSyncUnverified) {
		t.Fatalf("unverified head admitted: %v", err)
	}
	if _, err := readOnly.BuildVersionLog(ctx, SyncLogInput{ID: "second", CreatedAt: now}, in, now); !errors.Is(err, nipae.ErrDerivationUnavailable) {
		t.Fatalf("read-only signer published: %v", err)
	}

	var sent []nostr.Event
	publish := func(_ context.Context, e nostr.Event) error { sent = append(sent, e); return nil }
	agent := state.AgentConfig{ID: c.LocalAgentID, Name: "Public agent", WorkspaceDir: "/private/config", SystemPrompt: "secret prompt"}
	core, err := c.PublishCore(ctx, agent, now, nil, publish)
	if err != nil || len(sent) != 1 {
		t.Fatalf("publish core: %v", err)
	}
	if same, err := c.PublishCore(ctx, agent, now, core, publish); err != nil || same != nil {
		t.Fatalf("unchanged core republished: %v", err)
	}
	agent.MemoryProfile = "New configured profile"
	refresh, err := c.PublishCore(ctx, agent, now, core, publish)
	if err != nil || len(sent) != 2 || refresh.CreatedAt != core.CreatedAt+1 || !reflect.DeepEqual(refresh.Tags, core.Tags) {
		t.Fatalf("changed core: %v", err)
	}
	newCore, err := c.DecodeHead(ctx, *refresh, now)
	if err != nil || newCore.Profile != agent.MemoryProfile {
		t.Fatalf("core contains wrong profile: %+v %v", newCore, err)
	}

	projectCheck := func(_ context.Context, ref SyncRef, key string) error {
		if key != in.Record.PartitionKey {
			return ErrSyncIneligible
		}
		return nil
	}
	body := &SyncLink{Partition: h.Record.Partition, Kind: LinkRelatedTo, SourceLineageID: in.Lineage.ID, TargetLineageID: "other local lineage", Evidence: []string{in.Record.ID}, State: LinkProposed, Class: "explicit"}
	linkOp := SyncLogInput{ID: "link operation", CreatedAt: now}
	if _, err := c.BuildGraphLog(ctx, linkOp, "private local link", body, projectCheck, now); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("pending link published: %v", err)
	}
	body.State = LinkActive
	badEvidence := func(_ context.Context, ref SyncRef, key string) error {
		if ref.Kind == "version" {
			return ErrSyncIneligible
		}
		return projectCheck(ctx, ref, key)
	}
	if _, err := c.BuildGraphLog(ctx, linkOp, "private local link", body, badEvidence, now); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("link with ineligible evidence published: %v", err)
	}
	link, err := c.BuildGraphLog(ctx, linkOp, "private local link", body, projectCheck, now)
	if err != nil {
		t.Fatal(err)
	}
	parsedLink, err := c.DecodeLog(ctx, link, now)
	if err != nil {
		t.Fatal(err)
	}
	wireLink := parsedLink.Body.(*SyncLink)
	if !syncUUID(wireLink.TargetLineageID) || wireLink.SourceLineageID != l.ObjectID || !reflect.DeepEqual(wireLink.Evidence, []string{v.ObjectID}) {
		t.Fatalf("bad translated link: %+v", wireLink)
	}
	if _, err := c.EligibleLog(ctx, parsedLink, SyncLocalState{}, badEvidence); !errors.Is(err, ErrSyncIneligible) {
		t.Fatalf("received link with ineligible evidence accepted: %v", err)
	}

	workspaceSlot := workspace.ConfiguredMemoryWorkspace{AgentID: c.LocalAgentID, Path: t.TempDir()}
	c.Workspaces = NewWorkspaceIdentities(t.TempDir())
	c.ConfiguredWorkspaces = []workspace.ConfiguredMemoryWorkspace{workspaceSlot}
	workspaceID, err := c.Workspaces.Resolve(workspaceSlot)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := c.Workspaces.PortableWorkspaceID(workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	originID := uuid.NewString()
	if err := c.Workspaces.MapPortableWorkspace(workspaceSlot, originID); err != nil {
		t.Fatal(err)
	}
	wireBinding := SyncPartition{Scope: "project", WorkspaceID: originID}
	localProject, err := c.ResolvePartition(wireBinding)
	if err != nil {
		t.Fatal(err)
	}
	incoming := SyncHead{Verified: true, Address: strings.Repeat("b", 64), Value: h.Value, Order: h.Order}
	incomingRecord := *h.Record
	incomingRecord.LineageID, incomingRecord.VersionID = uuid.NewString(), uuid.NewString()
	incomingRecord.Partition, incomingRecord.Scope = wireBinding, "project"
	incoming.Record = &incomingRecord
	remoteLineage, _, err := c.MapEligibleHead(ctx, incoming, SyncLocalState{})
	if err != nil {
		t.Fatal(err)
	}
	edit := in
	edit.Record.ID, edit.Record.LineageID, edit.Record.PartitionKey, edit.Record.Scope = "project edit", remoteLineage.LocalID, localProject, "project"
	edit.Lineage = MemoryLineage{ID: remoteLineage.LocalID, HeadRecordID: edit.Record.ID, PartitionKey: localProject, Pinned: true}
	editBody, err := c.recordBody(ctx, edit, true)
	if err != nil || editBody.Partition != wireBinding || editBody.Partition.WorkspaceID == primary {
		t.Fatalf("editing replica changed wire binding: %+v %v", editBody.Partition, err)
	}

	k.unsupported = true
	if _, err := c.derive(ctx, "core"); !errors.Is(err, nipae.ErrDerivationUnavailable) {
		t.Fatalf("unsupported signer: %v", err)
	}
	if _, err := c.BuildVersionLog(ctx, SyncLogInput{ID: "lost derive", CreatedAt: now}, in, now); !errors.Is(err, nipae.ErrDerivationUnavailable) {
		t.Fatalf("cached capability still allowed signing: %v", err)
	}
	k.unsupported = false

	unknown := uuid.NewString()
	m, err := c.ResolveObject(ctx, "entity", unknown)
	if err != nil {
		t.Fatal(err)
	}
	echo, err := c.mapLocal(ctx, "entity", m.LocalID)
	if err != nil || m != echo || m.LocalID == unknown {
		t.Fatalf("remote inverse: %+v %+v %v", m, echo, err)
	}
}

func TestSyncPinOrdersAndLocalDenial(t *testing.T) {
	id := uuid.NewString()
	head := &SyncRecordBody{LineageID: id, Origin: MemoryOriginOwner, Type: "fact", Partition: SyncPartition{Scope: "user"},
		Eligibility: SyncEligibility{Pinned: true, DurableClass: "ordinary", SessionKind: MemorySessionInteractive}}
	stamp := SyncEventOrder{At: 42, ID: nostr.ID{0: 2}}
	unpin := SyncLineagePin{LineageID: id, Order: SyncEventOrder{At: 42, ID: nostr.ID{0: 1}}}
	stale := SyncLineagePin{LineageID: id, Pinned: true, Order: SyncEventOrder{At: 41}}
	if err := EvaluateSyncEligibility(nil, SyncEventOrder{}, SyncLocalState{}, unpin); !errors.Is(err, ErrSyncDependency) {
		t.Fatalf("pin first: %v", err)
	}
	if err := EvaluateSyncEligibility(head, stamp, SyncLocalState{}); err != nil {
		t.Fatal(err)
	}
	for _, pins := range [][]SyncLineagePin{{unpin, stale}, {stale, unpin}} {
		if err := EvaluateSyncEligibility(head, stamp, SyncLocalState{}, pins...); !errors.Is(err, ErrSyncIneligible) {
			t.Fatalf("unpin lost by arrival order: %v", err)
		}
	}
	for _, local := range []SyncLocalState{{Forgotten: true}, {Denied: true}, {Tombstoned: true}} {
		if err := EvaluateSyncEligibility(head, stamp, local); !errors.Is(err, ErrSyncIneligible) {
			t.Fatalf("local denial lost: %v", err)
		}
	}
}

func TestPortableWorkspaceOperatorMapping(t *testing.T) {
	a, b := NewWorkspaceIdentities(t.TempDir()), NewWorkspaceIdentities(t.TempDir())
	origin := workspace.ConfiguredMemoryWorkspace{AgentID: "local-first", Path: t.TempDir()}
	dest := workspace.ConfiguredMemoryWorkspace{AgentID: "local-second", Path: t.TempDir()}
	originID, err := a.Resolve(origin)
	if err != nil {
		t.Fatal(err)
	}
	destID, err := b.Resolve(dest)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := a.PortableWorkspaceID(originID)
	if err != nil || wire == originID {
		t.Fatalf("portable identity %s: %v", wire, err)
	}
	owner, agent := nostr.SecretKey{31: 2}, nostr.SecretKey{31: 1}
	c := &MemorySyncCodec{Space: MemorySpace{agent.Public(), owner.Public()}, Workspaces: b, ConfiguredWorkspaces: []workspace.ConfiguredMemoryWorkspace{dest}}
	p := SyncPartition{Scope: "project", WorkspaceID: wire}
	if _, err := c.ResolvePartition(p); !errors.Is(err, ErrUnboundWorkspace) {
		t.Fatalf("guessed binding: %v", err)
	}
	if err := b.MapPortableWorkspace(dest, wire); err != nil {
		t.Fatal(err)
	}
	if err := b.MapPortableWorkspace(workspace.ConfiguredMemoryWorkspace{AgentID: "other", Path: t.TempDir()}, wire); err == nil {
		t.Fatal("double workspace binding")
	}
	want, _ := (PartitionBinding{OwnerPubKey: owner.Public().Hex(), WorkspaceID: destID}).Key("project")
	if got, err := c.ResolvePartition(p); err != nil || got != want {
		t.Fatalf("mapped partition: %s %v", got, err)
	}
	got, err := c.outboundPartition(want, "project")
	if err != nil || got != p {
		t.Fatalf("outbound portable partition: %+v %v", got, err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), destID) {
		t.Fatal("local workspace ID serialized")
	}
}
