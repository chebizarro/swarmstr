package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"

	"metiq/internal/nostr/nipae"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

const (
	MemoryLogGroup  = "metiq-memory-log"
	memoryLogType   = "memory-log"
	memoryLogSchema = "metiq.memory-log.v1"
	memoryHeadAlt   = "encrypted agent memory record"
	syncSlugPrefix  = "mem/metiq/"
)

var (
	ErrSyncIneligible = errors.New("memory object is ineligible for sync")
	ErrSyncDependency = errors.New("memory sync dependency missing")
	ErrForeignEngram  = errors.New("engram belongs to another application")
	ErrSyncUnverified = errors.New("memory head unverified: nip44_derive unavailable")
)

type MemoryKeyHolder interface {
	Sign(context.Context, *nostr.Event) error
	Encrypt(context.Context, nostr.PubKey, string) (string, error)
	Decrypt(context.Context, nostr.PubKey, string) (string, error)
	Derive(context.Context, nostr.PubKey, string) (string, error)
}

// MemorySyncCodec has no relay lifecycle or replica-apply responsibility.
type MemorySyncCodec struct {
	Space                MemorySpace
	Keys                 MemoryKeyHolder
	Objects              SyncObjectStore
	Workspaces           *WorkspaceIdentities
	ConfiguredWorkspaces []workspace.ConfiguredMemoryWorkspace
	// LocalAgentID is selected by daemon configuration for Space.Agent.
	LocalAgentID    string
	RemoteKeyHolder bool
	canDerive       atomic.Bool
	oversize        atomic.Bool
	signLog         sync.Mutex
}

func (c *MemorySyncCodec) Filters(live bool) []nostr.Filter {
	if !c.Space.valid() {
		return nil
	}
	return []nostr.Filter{
		{Kinds: []nostr.Kind{cascadia.NIPAE_AGENT_ENGRAM}, Authors: []nostr.PubKey{c.Space.Agent}, Tags: nostr.TagMap{cascadia.TagP: {c.Space.Owner.Hex()}}, LimitZero: live},
		{Kinds: []nostr.Kind{cascadia.NIP78_APP_DATA_REGULAR}, Authors: []nostr.PubKey{c.Space.Agent}, Tags: nostr.TagMap{cascadia.TagP: {c.Space.Owner.Hex()}, cascadia.TagD: {MemoryLogGroup}}, LimitZero: live},
	}
}

type SyncPartition struct {
	Scope       string `json:"scope"`
	WorkspaceID string `json:"workspace_id,omitempty"` // Portable UUID, never a local ID.
}

func (p SyncPartition) valid() bool {
	switch p.Scope {
	case MemoryRecordScopeUser, MemoryRecordScopeAgent:
		return p.WorkspaceID == ""
	case MemoryRecordScopeProject:
		return syncUUID(p.WorkspaceID)
	}
	return false
}

func (c *MemorySyncCodec) ResolvePartition(p SyncPartition) (string, error) {
	if !c.Space.valid() || !p.valid() {
		return "", ErrSyncIneligible
	}
	b := PartitionBinding{OwnerPubKey: c.Space.Owner.Hex(), AgentID: c.LocalAgentID}
	if p.Scope == MemoryRecordScopeProject {
		if c.Workspaces == nil {
			return "", ErrUnboundWorkspace
		}
		var err error
		b.WorkspaceID, err = c.Workspaces.ResolvePortableWorkspace(p.WorkspaceID, c.ConfiguredWorkspaces)
		if err != nil {
			return "", err
		}
	}
	return b.Key(p.Scope)
}

func (c *MemorySyncCodec) outboundPartition(key, scope string) (SyncPartition, error) {
	p := SyncPartition{Scope: scope}
	if !c.Space.valid() {
		return p, ErrSyncIneligible
	}
	if scope == MemoryRecordScopeProject {
		var parts []string
		if c.Workspaces == nil || !strings.HasPrefix(key, "mg1:") || json.Unmarshal([]byte(key[4:]), &parts) != nil ||
			len(parts) != 3 || parts[0] != scope || parts[1] != c.Space.Owner.Hex() {
			return p, ErrSyncIneligible
		}
		var err error
		p.WorkspaceID, err = c.Workspaces.PortableWorkspaceID(parts[2])
		if err != nil {
			return p, err
		}
	}
	bound, err := c.ResolvePartition(p)
	if err != nil {
		return p, err
	}
	if bound != key {
		return p, ErrSyncIneligible
	}
	return p, nil
}

// SyncEligibility carries only classifications, never actor or session IDs.
// DurableClass and OperatorApproved must come from trusted store admission,
// not generic record metadata supplied by a tool or remote caller.
type SyncEligibility struct {
	Pinned           bool              `json:"pinned"`
	OperatorApproved bool              `json:"operator_approved"`
	DurableClass     string            `json:"durable_class"` // "ordinary" or "durable".
	SessionKind      MemorySessionKind `json:"session_kind"`
	Tainted          bool              `json:"tainted"`
	Recalled         bool              `json:"recalled"`
	Transient        bool              `json:"transient"`
}

type SyncEventOrder struct {
	At nostr.Timestamp
	ID nostr.ID
}

func (a SyncEventOrder) laterThan(b SyncEventOrder) bool {
	return a.At > b.At || a.At == b.At && bytes.Compare(a.ID[:], b.ID[:]) < 0
}

type SyncLineagePin struct {
	LineageID string
	Pinned    bool
	Order     SyncEventOrder
}
type SyncLocalState struct{ Forgotten, Denied, Tombstoned bool }

// EvaluateSyncEligibility uses the latest matching pin after the head. An
// operation received before its head must stay pending; this function is pure.
func EvaluateSyncEligibility(head *SyncRecordBody, order SyncEventOrder, local SyncLocalState, pins ...SyncLineagePin) error {
	if head == nil {
		return ErrSyncDependency
	}
	if local.Forgotten || local.Denied || local.Tombstoned {
		return ErrSyncIneligible
	}
	e := head.Eligibility
	for _, p := range pins {
		if p.LineageID == head.LineageID && p.Order.laterThan(order) {
			e.Pinned, order = p.Pinned, p.Order
		}
	}
	if (e.DurableClass != "ordinary" && e.DurableClass != "durable") ||
		!(e.Pinned || e.OperatorApproved || e.DurableClass == "durable") ||
		(head.Origin != MemoryOriginOwner && head.Origin != MemoryOriginAgent) ||
		e.SessionKind != MemorySessionInteractive || e.Tainted || e.Recalled || e.Transient ||
		head.Type == MemoryRecordTypeEpisode || !head.Partition.valid() {
		return ErrSyncIneligible
	}
	return nil
}

type SyncRecordBody struct {
	V           int               `json:"v"`
	LineageID   string            `json:"lineage_id"`
	VersionID   string            `json:"version_id"`
	Type        string            `json:"type"`
	Scope       string            `json:"scope"`
	Subject     string            `json:"subject"`
	Summary     string            `json:"summary"`
	Tags        []string          `json:"tags"`
	Confidence  float64           `json:"confidence"`
	ValidFrom   *time.Time        `json:"valid_from,omitempty"`
	ValidUntil  *time.Time        `json:"valid_until,omitempty"`
	Origin      MemoryOriginClass `json:"origin_class"`
	Partition   SyncPartition     `json:"partition"`
	Eligibility SyncEligibility   `json:"eligibility"`
}

func (r SyncRecordBody) valid() bool {
	return r.V == 1 && syncUUID(r.LineageID) && syncUUID(r.VersionID) && r.Scope == r.Partition.Scope && r.Partition.valid() &&
		slices.Contains([]string{MemoryRecordTypePreference, MemoryRecordTypeDecision, MemoryRecordTypeConstraint, MemoryRecordTypeFact, MemoryRecordTypeEpisode, MemoryRecordTypeToolLesson, MemoryRecordTypeSummary, MemoryRecordTypeArtifactRef, MemoryRecordTypeFeedback, MemoryRecordTypeReference}, r.Type) &&
		syncConfidence(r.Confidence) && (r.ValidFrom == nil || r.ValidUntil == nil || !r.ValidUntil.Before(*r.ValidFrom))
}

func syncConfidence(f float64) bool { return !math.IsNaN(f) && f >= 0 && f <= 1 }

// SyncRecordInput is an authority read, paired with the lineage from the same
// read view. Current head is required for engrams, not historical log versions.
type SyncRecordInput struct {
	Record                    MemoryRecord
	Lineage                   MemoryLineage
	Durable, OperatorApproved bool
	Local                     SyncLocalState
}

func syncMetadataFlag(m map[string]any, k string) bool {
	switch v := m[k].(type) {
	case bool:
		return v
	case string:
		v = strings.TrimSpace(v)
		return strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
	}
	return false
}

func (in SyncRecordInput) eligibility() SyncEligibility {
	r := in.Record
	class := "ordinary"
	if in.Durable {
		class = "durable"
	}
	return SyncEligibility{Pinned: in.Lineage.Pinned, OperatorApproved: in.OperatorApproved, DurableClass: class,
		SessionKind: r.SessionKind, Tainted: r.Taint.ExternalTool || r.Taint.Network, Recalled: r.RecalledContent,
		Transient: r.Source.Kind == MemorySourceKindSessionSummary || syncMetadataFlag(r.Metadata, "transient") || syncMetadataFlag(r.Metadata, "raw_episode") || syncMetadataFlag(r.Metadata, "chatter")}
}

func (c *MemorySyncCodec) recordBody(ctx context.Context, in SyncRecordInput, current bool) (SyncRecordBody, error) {
	r, l := in.Record, in.Lineage
	var h SyncRecordBody
	if r.ID == "" || l.ID == "" || r.LineageID != l.ID || r.PartitionKey != l.PartitionKey ||
		current && l.HeadRecordID != r.ID || r.DeletedAt != nil || l.RetiredAt != nil || syncMetadataFlag(r.Metadata, "durable_import") ||
		in.Local.Forgotten || in.Local.Denied || in.Local.Tombstoned {
		return h, ErrSyncIneligible
	}
	h = SyncRecordBody{V: 1, Type: r.Type, Scope: r.Scope, Subject: r.Subject, Summary: r.Summary, Tags: append([]string{}, r.Tags...),
		Confidence: r.Confidence, ValidFrom: syncTime(r.ValidFrom), ValidUntil: r.ValidUntil, Origin: r.OriginClass,
		Partition: SyncPartition{Scope: r.Scope}, Eligibility: in.eligibility()}
	var err error
	h.Partition, err = c.lineagePartition(ctx, l, r.Scope)
	if err != nil {
		return h, err
	}
	if err := EvaluateSyncEligibility(&h, SyncEventOrder{}, in.Local); err != nil {
		return h, err
	}
	o, err := c.mapLocal(ctx, "lineage", l.ID)
	if err != nil {
		return h, err
	}
	if h.Partition.WorkspaceID != "" {
		if _, err := c.Objects.MapSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "lineage", ObjectID: o.ObjectID, WorkspaceID: h.Partition.WorkspaceID}); err != nil {
			return h, err
		}
	}
	v, err := c.mapLocal(ctx, "version", r.ID)
	if err != nil {
		return h, err
	}
	h.LineageID, h.VersionID = o.ObjectID, v.ObjectID
	if !h.valid() {
		return h, ErrSyncIneligible
	}
	return h, nil
}

func (c *MemorySyncCodec) mapLocal(ctx context.Context, kind, id string) (SyncObject, error) {
	if c.Objects == nil {
		return SyncObject{}, errors.New("missing memory sync authority")
	}
	return c.Objects.MapSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: kind, LocalID: id})
}

func (c *MemorySyncCodec) ResolveObject(ctx context.Context, kind, id string) (SyncObject, error) {
	if c.Objects == nil {
		return SyncObject{}, errors.New("missing memory sync authority")
	}
	return c.Objects.MapSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: kind, ObjectID: id})
}

func fitsSignerDecrypt(cipher string) bool {
	// NIP-44 uses standard base64, so its ciphertext needs no JSON escapes.
	// Account for the request ID, peer and method envelope independently.
	const overhead = len(`{"id":"","method":"nip44_decrypt","params":["",""]}`) + 32 + 64
	return len(cipher) <= nipae.MaxPlaintextBytes-overhead
}

// Decrypt responses quote the entire JSON string a second time. Reserve room
// for the request ID as well as the response wrapper; enforce on both sides.
func syncPlaintextLimit(plain []byte) error {
	if !utf8.Valid(plain) {
		return errors.New("invalid UTF-8 in memory sync payload")
	}
	wrapped, err := json.Marshal(struct {
		ID     string `json:"id"`
		Result string `json:"result"`
	}{strings.Repeat("x", 64), string(plain)})
	if err != nil {
		return err
	}
	request, err := json.Marshal(struct {
		ID     string   `json:"id"`
		Method string   `json:"method"`
		Params []string `json:"params"`
	}{strings.Repeat("x", 64), "nip44_encrypt", []string{strings.Repeat("0", 64), string(plain)}})
	if err != nil {
		return err
	}
	if max(len(wrapped), len(request)) > nipae.MaxPlaintextBytes {
		return nipae.ErrPlaintextTooLarge
	}
	return nil
}

func (c *MemorySyncCodec) derive(ctx context.Context, slug string) (string, error) {
	if c.Keys == nil {
		return "", nipae.ErrDerivationUnavailable
	}
	d, err := c.Keys.Derive(ctx, c.Space.Owner, slug)
	if err != nil {
		if errors.Is(err, nipae.ErrDerivationUnavailable) {
			c.canDerive.Store(false)
		}
		return "", err
	}
	if !syncHex(d) {
		return "", errors.New("key holder returned invalid memory address")
	}
	c.canDerive.Store(true)
	return d, nil
}

func (c *MemorySyncCodec) address(ctx context.Context, m SyncObject, slug string) (string, error) {
	if m.Address != "" && c.canDerive.Load() {
		return m.Address, nil
	}
	d, err := c.derive(ctx, slug)
	if err != nil {
		return "", err
	}
	if _, err = c.Objects.MapSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: m.Kind, ObjectID: m.ObjectID, Address: d}); err != nil {
		return "", err
	}
	return d, nil
}

func (c *MemorySyncCodec) sign(ctx context.Context, ev nostr.Event, plain []byte) (nostr.Event, error) {
	if !c.Space.valid() || c.Keys == nil {
		return nostr.Event{}, errors.New("missing memory key holder or space")
	}
	if err := syncPlaintextLimit(plain); err != nil {
		return nostr.Event{}, err
	}
	// New publications must fit remote readers and signers. Do not apply
	// this tighter cap when decoding history authored before the limit.
	// The next NIP-44 padding bucket (48 KiB) already exceeds the NIP-46
	// limit when base64-encoded, even without the enclosing event.
	if len(plain) > 40<<10 {
		return nostr.Event{}, nipae.ErrPlaintextTooLarge
	}
	cipher, err := c.Keys.Encrypt(ctx, c.Space.Owner, string(plain))
	if err != nil {
		return nostr.Event{}, err
	}
	if cipher == "" {
		return nostr.Event{}, errors.New("empty memory ciphertext from key holder")
	}
	ev.Content = cipher
	return c.signSyncEvent(ctx, ev)
}

func (c *MemorySyncCodec) signSyncEvent(ctx context.Context, ev nostr.Event) (nostr.Event, error) {
	expected := ev
	expected.Tags = copySyncTags(ev.Tags)
	if err := c.Keys.Sign(ctx, &ev); err != nil {
		return nostr.Event{}, err
	}
	if ev.PubKey != c.Space.Agent || ev.Kind != expected.Kind || ev.CreatedAt != expected.CreatedAt || ev.Content != expected.Content || !exactSyncTags(ev.Tags, expected.Tags) || !ev.CheckID() || !ev.VerifySignature() {
		return nostr.Event{}, errors.New("invalid memory signature from key holder")
	}
	return ev, nil
}

func syncHeadTags(d string, owner nostr.PubKey) nostr.Tags {
	return nostr.Tags{{cascadia.TagD, d}, {cascadia.TagP, owner.Hex()}, {cascadia.TagAlt, memoryHeadAlt}, {cascadia.TagProtected}}
}
func syncLogTags(owner nostr.PubKey) nostr.Tags {
	return nostr.Tags{{cascadia.TagD, MemoryLogGroup}, {cascadia.TagP, owner.Hex()}, {cascadia.TagType, memoryLogType}, {cascadia.TagSchema, memoryLogSchema}, {cascadia.TagProtected}}
}
func exactSyncTags(have, want nostr.Tags) bool {
	if len(have) != len(want) {
		return false
	}
	for _, tag := range want {
		count := 0
		for _, actual := range have {
			if slices.Equal(actual, tag) {
				count++
			}
		}
		if count != 1 {
			return false
		}
	}
	return true
}

func (c *MemorySyncCodec) buildEngram(ctx context.Context, m SyncObject, b nipae.Body, now time.Time, prior *nostr.Event) (nostr.Event, error) {
	plain, err := nipae.EncodeBody(b)
	if err != nil {
		return nostr.Event{}, err
	}
	if err := syncPlaintextLimit(plain); err != nil {
		return nostr.Event{}, err
	}
	d, err := c.address(ctx, m, b.Slug)
	if err != nil {
		return nostr.Event{}, err
	}
	t := nostr.Timestamp(now.Unix())
	if prior != nil {
		if prior.Kind != cascadia.NIPAE_AGENT_ENGRAM || prior.PubKey != c.Space.Agent || !exactSyncTags(prior.Tags, syncHeadTags(d, c.Space.Owner)) ||
			prior.CreatedAt < 0 || int64(prior.CreatedAt) >= now.Add(10*time.Minute).Unix() {
			return nostr.Event{}, errors.New("invalid previous memory head")
		}
		if prior.CreatedAt >= t {
			t = prior.CreatedAt + 1
		}
	}
	return c.sign(ctx, nostr.Event{PubKey: c.Space.Agent, Kind: cascadia.NIPAE_AGENT_ENGRAM, CreatedAt: t, Tags: syncHeadTags(d, c.Space.Owner)}, plain)
}

func (c *MemorySyncCodec) BuildHead(ctx context.Context, in SyncRecordInput, now time.Time, prior *nostr.Event) (nostr.Event, error) {
	h, err := c.recordBody(ctx, in, true)
	if err != nil {
		return nostr.Event{}, err
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return nostr.Event{}, err
	}
	m, err := c.mapLocal(ctx, "lineage", in.Lineage.ID)
	if err != nil {
		return nostr.Event{}, err
	}
	return c.buildEngram(ctx, m, nipae.Body{Slug: syncSlugPrefix + h.LineageID, Value: &in.Record.Text, Extra: map[string]json.RawMessage{"metiq": raw}}, now, prior)
}

// RefreshCore yields a new signed publication only when the configured public
// profile changes. The worker passes the last signed core from its event set.
func (c *MemorySyncCodec) RefreshCore(ctx context.Context, agent state.AgentConfig, now time.Time, prior *nostr.Event) (*nostr.Event, error) {
	if !c.Space.valid() || agent.ID == "" || agent.ID != c.LocalAgentID {
		return nil, ErrSyncIneligible
	}
	profile := agent.MemoryProfile
	if profile == "" {
		profile = agent.Name
	}
	if prior != nil {
		head, err := c.DecodeHead(ctx, *prior, now)
		if err != nil {
			return nil, err
		}
		if !head.Verified {
			return nil, ErrSyncUnverified
		}
		if head.Slug != nipae.CoreSlug {
			return nil, errors.New("previous core event is not a core record")
		}
		if head.Profile == profile {
			return nil, nil
		}
	}
	m, err := c.mapLocal(ctx, "core", nipae.CoreSlug)
	if err != nil {
		return nil, err
	}
	e, err := c.buildEngram(ctx, m, nipae.Body{Slug: nipae.CoreSlug, Profile: profile}, now, prior)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

type SyncHead struct {
	Slug, Profile string
	Value         *string
	Record        *SyncRecordBody
	Verified      bool
	Order         SyncEventOrder
	Address       string
}

func (c *MemorySyncCodec) decrypt(ctx context.Context, cipher string) (string, error) {
	if c.Keys == nil {
		return "", errors.New("missing memory key holder")
	}
	plain, err := c.Keys.Decrypt(ctx, c.Space.Owner, cipher)
	if err != nil {
		return "", err
	}
	return plain, syncPlaintextLimit([]byte(plain))
}

func (c *MemorySyncCodec) validateSyncHead(v nipae.Validator, e nostr.Event, now time.Time) (nipae.Address, error) {
	if !c.Space.valid() {
		return nipae.Address{}, ErrSyncIneligible
	}
	a, err := v.ValidateEnvelope(e, now)
	if err != nil {
		return a, err
	}
	if !exactSyncTags(e.Tags, syncHeadTags(a.D, c.Space.Owner)) {
		return a, errors.New("invalid memory head tags")
	}
	return a, nil
}

func (c *MemorySyncCodec) DecodeHead(ctx context.Context, e nostr.Event, now time.Time) (SyncHead, error) {
	var h SyncHead
	v := nipae.Validator{Agent: c.Space.Agent, Owner: c.Space.Owner, Decrypt: c.decrypt, Derive: c.verifyAddress}
	a, err := c.validateSyncHead(v, e, now)
	if err != nil {
		return h, err
	}
	candidate, err := v.Validate(ctx, e, now)
	if err != nil {
		return h, err
	}
	b := candidate.Body()
	h = SyncHead{Slug: b.Slug, Profile: b.Profile, Value: b.Value, Verified: candidate.Verified(), Order: SyncEventOrder{e.CreatedAt, e.ID}, Address: a.D}
	if b.Slug != nipae.CoreSlug {
		if b.Value == nil && len(b.Extra["metiq"]) == 0 && strings.HasPrefix(b.Slug, syncSlugPrefix) && syncUUID(strings.TrimPrefix(b.Slug, syncSlugPrefix)) {
			return h, nil
		}
		var r SyncRecordBody
		err := decodeSyncRecord(b.Extra["metiq"], &r)
		if err != nil || b.Slug != syncSlugPrefix+r.LineageID {
			return SyncHead{}, errors.New("invalid metiq head body")
		}
		h.Record = &r
	}
	return h, nil
}

func (h SyncHead) targets() (lineage, version string) {
	if h.Record != nil {
		return h.Record.LineageID, h.Record.VersionID
	}
	if h.Slug != nipae.CoreSlug {
		return strings.TrimPrefix(h.Slug, syncSlugPrefix), ""
	}
	return "", ""
}

// EligibleHead checks content-bearing heads; tombstones do not admit content.
func (c *MemorySyncCodec) EligibleHead(h SyncHead, local SyncLocalState, pins ...SyncLineagePin) (string, error) {
	if !h.Verified {
		return "", ErrSyncUnverified
	}
	if h.Value == nil {
		return "", ErrSyncIneligible
	}
	if err := EvaluateSyncEligibility(h.Record, h.Order, local, pins...); err != nil {
		return "", err
	}
	return c.ResolvePartition(h.Record.Partition)
}

func (c *MemorySyncCodec) MapEligibleHead(ctx context.Context, h SyncHead, local SyncLocalState, pins ...SyncLineagePin) (lineage, version SyncObject, err error) {
	if _, err = c.EligibleHead(h, local, pins...); err != nil {
		return
	}
	if c.Objects == nil {
		return lineage, version, errors.New("missing memory sync authority")
	}
	lineage, err = c.Objects.MapSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "lineage", ObjectID: h.Record.LineageID, Address: h.Address, WorkspaceID: h.Record.Partition.WorkspaceID})
	if err != nil {
		return
	}
	version, err = c.ResolveObject(ctx, "version", h.Record.VersionID)
	return
}

func syncTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// PublishCore publishes the configured profile through a caller-owned relay
// seam. The caller retains the signed event even if a relay fails and retries
// that event through reconciliation rather than rebuilding it.
func (c *MemorySyncCodec) PublishCore(ctx context.Context, agent state.AgentConfig, now time.Time, prior *nostr.Event, publish func(context.Context, nostr.Event) error) (*nostr.Event, error) {
	if publish == nil {
		return nil, errors.New("missing memory publication sink")
	}
	event, err := c.RefreshCore(ctx, agent, now, prior)
	if err != nil || event == nil {
		return event, err
	}
	return event, publish(ctx, *event)
}

// A previously verified mapping may answer address checks after this codec
// has established the key holder supports derivation. Never cache a value
// taken from an unchecked tag.
func (c *MemorySyncCodec) verifyAddress(ctx context.Context, slug string) (string, error) {
	if slug != nipae.CoreSlug && (!strings.HasPrefix(slug, syncSlugPrefix) || !syncUUID(strings.TrimPrefix(slug, syncSlugPrefix))) {
		return "", ErrForeignEngram
	}
	if c.Objects != nil && c.canDerive.Load() {
		q := SyncObjectRequest{Space: c.Space, Kind: "lineage", ObjectID: strings.TrimPrefix(slug, syncSlugPrefix)}
		if slug == nipae.CoreSlug {
			q = SyncObjectRequest{Space: c.Space, Kind: "core", LocalID: nipae.CoreSlug}
		}
		if q.valid() {
			m, ok, err := c.Objects.lookupSyncObject(ctx, q)
			if err != nil {
				return "", err
			}
			if ok && m.Address != "" {
				return m.Address, nil
			}
		}
	}
	return c.derive(ctx, slug)
}

// Missing safety fields must not silently decode as false.
func syncRequired(raw []byte, keys ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, key := range keys {
		for name := range fields {
			if name != key && strings.EqualFold(name, key) {
				return nil, errors.New("ambiguous memory sync field: " + name)
			}
		}
	}
	for _, key := range keys {
		if value, ok := fields[key]; !ok || bytes.Equal(value, []byte("null")) {
			return nil, errors.New("missing required memory sync field: " + key)
		}
	}
	return fields, nil
}

func decodeSyncRecord(raw []byte, r *SyncRecordBody) error {
	fields, err := syncRequired(raw, "v", "lineage_id", "version_id", "scope", "type", "subject", "summary", "tags", "confidence", "origin_class", "partition", "eligibility")
	if err != nil {
		return err
	}
	if _, err := syncRequired(fields["eligibility"], "pinned", "operator_approved", "durable_class", "session_kind", "tainted", "recalled", "transient"); err != nil {
		return err
	}
	if err := syncExactKeys(raw, "valid_from", "valid_until"); err != nil {
		return err
	}
	if err := syncExactKeys(fields["partition"], "scope", "workspace_id"); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, r); err != nil || !r.valid() {
		return ErrSyncIneligible
	}
	return nil
}

func copySyncTags(tags nostr.Tags) nostr.Tags {
	out := slices.Clone(tags)
	for i, tag := range out {
		out[i] = slices.Clone(tag)
	}
	return out
}

func syncExactKeys(raw []byte, canonical ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for name := range fields {
		for _, key := range canonical {
			if name != key && strings.EqualFold(name, key) {
				return errors.New("ambiguous memory sync field: " + name)
			}
		}
	}
	return nil
}

func (c *MemorySyncCodec) lineagePartition(ctx context.Context, l MemoryLineage, scope string) (SyncPartition, error) {
	if scope == MemoryRecordScopeProject && c.Objects != nil {
		q := SyncObjectRequest{Space: c.Space, Kind: "lineage", LocalID: l.ID}
		m, ok, err := c.Objects.lookupSyncObject(ctx, q)
		if err != nil {
			return SyncPartition{}, err
		}
		if ok && m.WorkspaceID != "" {
			p := SyncPartition{Scope: scope, WorkspaceID: m.WorkspaceID}
			key, err := c.ResolvePartition(p)
			if err != nil {
				return SyncPartition{}, err
			}
			if key != l.PartitionKey {
				return SyncPartition{}, ErrSyncIneligible
			}
			return p, nil
		}
	}
	return c.outboundPartition(l.PartitionKey, scope)
}
