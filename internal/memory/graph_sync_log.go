package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
)

type SyncOperation struct {
	V            int             `json:"v"`
	OperationID  string          `json:"operation_id"`
	Kind         string          `json:"object_kind"`
	ObjectID     string          `json:"object_id"`
	Predecessors []string        `json:"predecessors,omitempty"`
	CreatedAt    int64           `json:"created_at"`
	Body         json.RawMessage `json:"body"`
}

type SyncVersion struct {
	Record SyncRecordBody `json:"record"`
	Text   string         `json:"text"`
}

type SyncLineage struct {
	Partition SyncPartition `json:"partition"`
	Pinned    bool          `json:"pinned"`
	RetiredAt *time.Time    `json:"retired_at,omitempty"`
}

// SyncRef is local only inside an authority snapshot, and contains a wire
// object UUID inside a decoded operation. Kind is always a closed enum.
type SyncRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type SyncAlias struct {
	MentionID string `json:"mention_id"`
	Label     string `json:"label"`
}
type SyncEntity struct {
	Partition SyncPartition `json:"partition"`
	Kind      EntityKind    `json:"kind"`
	Aliases   []SyncAlias   `json:"aliases"`
}
type SyncMention struct {
	Partition  SyncPartition `json:"partition"`
	VersionID  string        `json:"version_id"`
	Kind       EntityKind    `json:"kind"`
	Label      string        `json:"label"`
	ByteStart  int           `json:"byte_start"`
	ByteEnd    int           `json:"byte_end"`
	Confidence float64       `json:"confidence"`
}
type SyncAssignment struct {
	Partition SyncPartition `json:"partition"`
	MentionID string        `json:"mention_id"`
	EntityID  string        `json:"entity_id,omitempty"`
}
type SyncLink struct {
	Partition       SyncPartition    `json:"partition"`
	Kind            LinkKind         `json:"kind"`
	SourceLineageID string           `json:"source_lineage_id"`
	TargetLineageID string           `json:"target_lineage_id"`
	Evidence        []string         `json:"evidence_version_ids"`
	Confidence      float64          `json:"confidence"`
	State           LinkState        `json:"state"`
	Class           string           `json:"class"` // reviewed, explicit, structural.
	Producer        GraphSourceClass `json:"producer,omitempty"`
	AssertionKey    string           `json:"assertion_key,omitempty"`
}
type SyncDecisionChange struct {
	AssignmentID string `json:"assignment_id"`
	MentionID    string `json:"mention_id"`
	EntityID     string `json:"entity_id,omitempty"`
}
type SyncDecision struct {
	Partition SyncPartition           `json:"partition"`
	Operation EntityDecisionOperation `json:"operation"`
	Changes   []SyncDecisionChange    `json:"changes"`
}
type SyncRevoke struct {
	ObjectIDs []string `json:"object_ids"`
}

// SyncDependencyCheck reads the trusted snapshot local to the direction of the
// transfer. It must return ErrSyncDependency for missing references, test
// eligibility (not only existence) for records, evidence and assignments, and
// verify the binding equals partition. Apply/staging is deliberately separate.
type SyncDependencyCheck func(context.Context, SyncRef, string) error

type SyncLogInput struct {
	// ID is a stable local operation key. Retries use the signed event returned
	// by the first build, not a new signing call.
	ID           string
	Predecessors []string // local operation keys
	CreatedAt    time.Time
}

// syncLogBody is a closed union. Both directions use the same structural
// validation and dependency traversal; publication additionally maps every
// reference before serialization.
type syncLogBody interface {
	refs(func(kind string, id *string) error) error
	binding() SyncPartition
	valid() bool
	kind() string
}

func (v *SyncVersion) kind() string                             { return "version" }
func (v *SyncVersion) binding() SyncPartition                   { return v.Record.Partition }
func (v *SyncVersion) valid() bool                              { return v.Record.valid() }
func (v *SyncVersion) refs(f func(string, *string) error) error { return nil }
func (l *SyncLineage) kind() string                             { return "lineage" }
func (l *SyncLineage) binding() SyncPartition                   { return l.Partition }
func (l *SyncLineage) valid() bool                              { return l.Partition.valid() }
func (l *SyncLineage) refs(f func(string, *string) error) error { return nil }

func (e *SyncEntity) kind() string           { return "entity" }
func (e *SyncEntity) binding() SyncPartition { return e.Partition }
func (e *SyncEntity) valid() bool {
	return e.Partition.valid() && e.Kind.Valid() && len(e.Aliases) > 0
}
func (e *SyncEntity) refs(f func(string, *string) error) error {
	for i := range e.Aliases {
		a := &e.Aliases[i]
		if a.Label == "" {
			return ErrSyncIneligible
		}
		if err := f("mention", &a.MentionID); err != nil {
			return err
		}
	}
	return nil
}

func (m *SyncMention) kind() string           { return "mention" }
func (m *SyncMention) binding() SyncPartition { return m.Partition }
func (m *SyncMention) valid() bool {
	return m.Partition.valid() && m.Kind.Valid() && m.Label != "" && m.ByteStart >= 0 && m.ByteEnd > m.ByteStart && syncConfidence(m.Confidence)
}
func (m *SyncMention) refs(f func(string, *string) error) error { return f("version", &m.VersionID) }

func (a *SyncAssignment) kind() string           { return "assignment" }
func (a *SyncAssignment) binding() SyncPartition { return a.Partition }
func (a *SyncAssignment) valid() bool            { return a.Partition.valid() }
func (a *SyncAssignment) refs(f func(string, *string) error) error {
	if err := f("mention", &a.MentionID); err != nil {
		return err
	}
	if a.EntityID != "" {
		return f("entity", &a.EntityID)
	}
	return nil
}
func (l *SyncLink) kind() string           { return "link" }
func (l *SyncLink) binding() SyncPartition { return l.Partition }
func (l *SyncLink) valid() bool {
	return l.Partition.valid() && l.Kind.Valid() && l.Kind != LinkMentions && (l.SourceLineageID != l.TargetLineageID || l.Kind == LinkSupersedes) && syncConfidence(l.Confidence) &&
		(l.Producer == "" && l.AssertionKey == "" || l.Producer.Valid() && (l.AssertionKey == "" || (len(l.AssertionKey) <= 256 && validGraphDiskID(l.AssertionKey)))) &&
		(l.State == LinkActive || l.State == LinkRemoved) && slices.Contains([]string{"reviewed", "explicit", "structural"}, l.Class) &&
		len(l.Evidence) > 0
}
func (l *SyncLink) refs(f func(string, *string) error) error {
	if err := f("lineage", &l.SourceLineageID); err != nil {
		return err
	}
	if err := f("lineage", &l.TargetLineageID); err != nil {
		return err
	}
	for i := range l.Evidence {
		if err := f("version", &l.Evidence[i]); err != nil {
			return err
		}
	}
	return nil
}
func (d *SyncDecision) kind() string           { return "entity_decision" }
func (d *SyncDecision) binding() SyncPartition { return d.Partition }
func (d *SyncDecision) valid() bool {
	return d.Partition.valid() && d.Operation.Valid() && len(d.Changes) > 0
}
func (d *SyncDecision) refs(f func(string, *string) error) error {
	seen := map[string]bool{}
	for i := range d.Changes {
		a := &d.Changes[i]
		if a.MentionID == "" || seen[a.MentionID] {
			return ErrSyncIneligible
		}
		seen[a.MentionID] = true
		if err := f("assignment", &a.AssignmentID); err != nil {
			return err
		}
		if err := f("mention", &a.MentionID); err != nil {
			return err
		}
		if a.EntityID != "" {
			if err := f("entity", &a.EntityID); err != nil {
				return err
			}
		}
	}
	return nil
}
func (*SyncRevoke) kind() string           { return "revoke" }
func (*SyncRevoke) binding() SyncPartition { return SyncPartition{} }
func (r *SyncRevoke) valid() bool {
	if len(r.ObjectIDs) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range r.ObjectIDs {
		if !syncUUID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func (*SyncRevoke) refs(func(string, *string) error) error { return nil }

func (c *MemorySyncCodec) BuildVersionLog(ctx context.Context, op SyncLogInput, in SyncRecordInput, now time.Time) (nostr.Event, error) {
	h, err := c.recordBody(ctx, in, false)
	if err != nil {
		return nostr.Event{}, err
	}
	return c.buildLog(ctx, op, h.VersionID, &SyncVersion{Record: h, Text: in.Record.Text}, now)
}

func (c *MemorySyncCodec) BuildLineageLog(ctx context.Context, op SyncLogInput, in SyncRecordInput, now time.Time, prior *nostr.Event) (nostr.Event, error) {
	if prior == nil {
		h, err := c.recordBody(ctx, in, true)
		if err != nil {
			return nostr.Event{}, err
		}
		return c.buildLog(ctx, op, h.LineageID, &SyncLineage{Partition: h.Partition, Pinned: in.Lineage.Pinned}, now)
	}
	// A state-only pin change must still reach replicas after an unpin makes
	// the content itself ineligible. It can target only an existing head.
	if in.Local.Forgotten || in.Local.Denied || in.Local.Tombstoned || in.Lineage.RetiredAt != nil || c.Objects == nil {
		return nostr.Event{}, ErrSyncIneligible
	}
	h, err := c.DecodeHead(ctx, *prior, now)
	if err != nil {
		return nostr.Event{}, err
	}
	if !h.Verified {
		return nostr.Event{}, ErrSyncUnverified
	}
	if h.Value == nil || h.Record == nil {
		return nostr.Event{}, ErrSyncIneligible
	}
	m, ok, err := c.Objects.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "lineage", LocalID: in.Lineage.ID})
	if err != nil {
		return nostr.Event{}, err
	}
	if !ok || m.Revoked || m.ObjectID != h.Record.LineageID {
		return nostr.Event{}, ErrSyncIneligible
	}
	partition, err := c.lineagePartition(ctx, in.Lineage, h.Record.Scope)
	if err != nil {
		return nostr.Event{}, err
	}
	if partition != h.Record.Partition {
		return nostr.Event{}, ErrSyncIneligible
	}
	return c.buildLog(ctx, op, m.ObjectID, &SyncLineage{Partition: partition, Pinned: in.Lineage.Pinned}, now)
}

// BuildGraphLog only takes closed, content-allowlisted graph body types. The
// snapshot check is mandatory for both the root object and all evidence.
// Its class/review/taint decisions come from the authority, not a model output.
func (c *MemorySyncCodec) BuildGraphLog(ctx context.Context, op SyncLogInput, localID string, body syncLogBody, check SyncDependencyCheck, now time.Time) (nostr.Event, error) {
	if check == nil || body == nil {
		return nostr.Event{}, ErrSyncIneligible
	}
	switch body.(type) {
	case *SyncEntity, *SyncMention, *SyncAssignment, *SyncLink, *SyncDecision:
	default:
		return nostr.Event{}, ErrSyncIneligible
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nostr.Event{}, err
	}
	copy, err := decodeSyncLogBody(body.kind(), raw)
	if err != nil {
		return nostr.Event{}, err
	}
	partition, err := c.ResolvePartition(copy.binding())
	if err != nil {
		return nostr.Event{}, err
	}
	root := SyncRef{copy.kind(), localID}
	if err := check(ctx, root, partition); err != nil {
		return nostr.Event{}, err
	}
	if err := copy.refs(func(kind string, id *string) error {
		// Decision assignment IDs are new objects carried in the atomic batch;
		// the owning mention and target entity are checked independently.
		if copy.kind() != "entity_decision" || kind != "assignment" {
			if err := check(ctx, SyncRef{kind, *id}, partition); err != nil {
				return err
			}
		}
		m, err := c.mapLocal(ctx, kind, *id)
		if err == nil {
			*id = m.ObjectID
		}
		return err
	}); err != nil {
		return nostr.Event{}, err
	}
	m, err := c.mapLocal(ctx, root.Kind, root.ID)
	if err != nil {
		return nostr.Event{}, err
	}
	if link, ok := copy.(*SyncLink); ok && link.Producer != "" {
		link.AssertionKey = portableLinkAssertionKey(link.Producer, link.Kind, link.SourceLineageID, link.TargetLineageID, m.ObjectID, link.Evidence)
	}
	return c.buildLog(ctx, op, m.ObjectID, copy, now)
}

func portableLinkAssertionKey(p GraphSourceClass, kind LinkKind, src, dst, link string, evidence []string) string {
	if kind == LinkContradicts && src > dst {
		src, dst = dst, src
	}
	parts := []string{"metiq-link/v1", string(p), string(kind), src, dst}
	if p == GraphSourceOperator || p == GraphSourceAgent {
		parts = append(parts, link) // Explicit assertions keep independent identity.
	}
	if syncProducerUsesEvidence(p) {
		ids := slices.Clone(evidence)
		slices.Sort(ids)
		parts = append(parts, slices.Compact(ids)...)
	}
	digest := sha256.Sum256(mustSyncJSON(parts))
	return hex.EncodeToString(digest[:])
}

func (c *MemorySyncCodec) buildLog(ctx context.Context, in SyncLogInput, objectID string, body syncLogBody, now time.Time) (nostr.Event, error) {
	if !body.valid() || in.CreatedAt.IsZero() || in.CreatedAt.Unix() < 0 || in.CreatedAt.After(now.Add(10*time.Minute)) {
		return nostr.Event{}, ErrSyncIneligible
	}
	if !c.canDerive.Load() {
		if _, err := c.derive(ctx, "core"); err != nil {
			return nostr.Event{}, err
		}
	}
	operation, err := c.mapLocal(ctx, "operation", in.ID)
	if err != nil {
		return nostr.Event{}, err
	}
	preds := make([]string, 0, len(in.Predecessors))
	for _, p := range in.Predecessors {
		m, err := c.mapLocal(ctx, "operation", p)
		if err != nil {
			return nostr.Event{}, err
		}
		preds = append(preds, m.ObjectID)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nostr.Event{}, err
	}
	envelope := SyncOperation{V: 1, OperationID: operation.ObjectID, Kind: body.kind(), ObjectID: objectID, Predecessors: preds, CreatedAt: in.CreatedAt.Unix(), Body: raw}
	if !envelope.valid() {
		return nostr.Event{}, ErrSyncIneligible
	}
	plain, err := json.Marshal(envelope)
	if err != nil {
		return nostr.Event{}, err
	}
	digest := sha256.Sum256(plain)
	publication := syncPublication{Space: c.Space.key(), OperationID: operation.ObjectID, Digest: hex.EncodeToString(digest[:])}
	c.signLog.Lock()
	defer c.signLog.Unlock()
	old, ok, err := c.Objects.lookupSyncPublication(ctx, publication.Space, publication.OperationID)
	if err != nil {
		return nostr.Event{}, err
	}
	if ok {
		if old.Digest != publication.Digest {
			return nostr.Event{}, errors.New("conflicting immutable memory operation")
		}
		return old.Event, nil
	}
	publication.Event, err = c.sign(ctx, nostr.Event{PubKey: c.Space.Agent, Kind: cascadia.NIP78_APP_DATA_REGULAR, Tags: syncLogTags(c.Space.Owner), CreatedAt: nostr.Timestamp(in.CreatedAt.Unix())}, plain)
	if err != nil {
		return nostr.Event{}, err
	}
	stored, err := c.Objects.rememberSyncPublication(ctx, publication)
	if err != nil {
		return nostr.Event{}, err
	}
	return stored.Event, nil
}

func (o SyncOperation) valid() bool {
	if o.V != 1 || o.CreatedAt < 0 || !syncUUID(o.OperationID) || !syncUUID(o.ObjectID) {
		return false
	}
	seen := map[string]bool{o.OperationID: true}
	for _, p := range o.Predecessors {
		if !syncUUID(p) || seen[p] {
			return false
		}
		seen[p] = true
	}
	return true
}

func decodeSyncLogBody(kind string, raw []byte) (syncLogBody, error) {
	var b syncLogBody
	switch kind {
	case "version":
		fields, err := syncRequired(raw, "record", "text")
		if err != nil {
			return nil, err
		}
		var record SyncRecordBody
		if err := decodeSyncRecord(fields["record"], &record); err != nil {
			return nil, err
		}
		b = &SyncVersion{}
	case "lineage":
		if _, err := syncRequired(raw, "pinned", "partition"); err != nil {
			return nil, err
		}
		b = &SyncLineage{}
	case "entity":
		b = &SyncEntity{}
	case "mention":
		b = &SyncMention{}
	case "assignment":
		b = &SyncAssignment{}
	case "link":
		b = &SyncLink{}
	case "entity_decision":
		b = &SyncDecision{}
	case "revoke":
		b = &SyncRevoke{}
	default:
		return nil, ErrSyncIneligible
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(b); err != nil || !b.valid() {
		return nil, ErrSyncIneligible
	}
	return b, nil
}

type SyncLog struct {
	Operation SyncOperation
	Order     SyncEventOrder
	Body      syncLogBody
}

func (c *MemorySyncCodec) validSyncLogEnvelope(e nostr.Event, now time.Time) bool {
	return c.Space.valid() && e.Kind == cascadia.NIP78_APP_DATA_REGULAR && e.PubKey == c.Space.Agent &&
		e.CreatedAt >= 0 && int64(e.CreatedAt) <= now.Add(10*time.Minute).Unix() && exactSyncTags(e.Tags, syncLogTags(c.Space.Owner)) && e.CheckID() && e.VerifySignature()
}

func (c *MemorySyncCodec) DecodeLog(ctx context.Context, e nostr.Event, now time.Time) (SyncLog, error) {
	var result SyncLog
	if !c.validSyncLogEnvelope(e, now) {
		return result, errors.New("invalid memory log event envelope")
	}
	plain, err := c.decrypt(ctx, e.Content)
	if err != nil {
		return result, err
	}
	// Use the same recursive duplicate-field rejection as the JSON authority.
	if err := rejectDuplicateGraphKeys(json.NewDecoder(bytes.NewBufferString(plain))); err != nil || !utf8.ValidString(plain) || !json.Valid([]byte(plain)) {
		return result, errors.New("invalid memory log JSON")
	}
	var op SyncOperation
	dec := json.NewDecoder(bytes.NewBufferString(plain))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&op); err != nil || !op.valid() || op.CreatedAt > now.Add(10*time.Minute).Unix() {
		return result, errors.New("invalid memory log operation")
	}
	b, err := decodeSyncLogBody(op.Kind, op.Body)
	if err != nil {
		return result, err
	}
	if err := b.refs(func(_ string, id *string) error {
		if !syncUUID(*id) {
			return ErrSyncIneligible
		}
		return nil
	}); err != nil {
		return result, err
	}
	switch v := b.(type) {
	case *SyncLink:
		if (v.Producer == "") != (v.AssertionKey == "") {
			return result, ErrSyncIneligible
		}
	case *SyncVersion:
		if v.Record.VersionID != op.ObjectID {
			return result, ErrSyncIneligible
		}
	case *SyncRevoke:
		if !slices.Contains(v.ObjectIDs, op.ObjectID) {
			return result, ErrSyncIneligible
		}
	}
	return SyncLog{op, SyncEventOrder{e.CreatedAt, e.ID}, b}, nil
}

// EligibleLog uses wire references against the receiver's local snapshot. A
// missing version/head/endpoint is not eligible to apply yet. Revokes are
// structurally valid without dependencies (their apply is MG6.6).
func (c *MemorySyncCodec) EligibleLog(ctx context.Context, log SyncLog, local SyncLocalState, check SyncDependencyCheck, pins ...SyncLineagePin) (string, error) {
	if log.Body == nil {
		return "", ErrSyncIneligible
	}
	if log.Operation.Kind == "revoke" {
		return "", nil
	}
	if local.Forgotten || local.Denied || local.Tombstoned {
		return "", ErrSyncIneligible
	}
	partition, err := c.ResolvePartition(log.Body.binding())
	if err != nil {
		return "", err
	}
	switch b := log.Body.(type) {
	case *SyncVersion:
		return partition, EvaluateSyncEligibility(&b.Record, log.Order, local, pins...)
	case *SyncLineage:
		if check == nil {
			return "", ErrSyncDependency
		}
		return partition, check(ctx, SyncRef{"lineage", log.Operation.ObjectID}, partition)
	default:
		if check == nil {
			return "", ErrSyncDependency
		}
		err := b.refs(func(kind string, id *string) error {
			if log.Operation.Kind == "entity_decision" && kind == "assignment" {
				return nil
			}
			return check(ctx, SyncRef{kind, *id}, partition)
		})
		return partition, err
	}
}

func (l SyncLog) Pin() (SyncLineagePin, bool) {
	body, ok := l.Body.(*SyncLineage)
	if !ok {
		return SyncLineagePin{}, false
	}
	return SyncLineagePin{LineageID: l.Operation.ObjectID, Pinned: body.Pinned, Order: l.Order}, true
}
