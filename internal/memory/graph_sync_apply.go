package memory

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"metiq/internal/nostr/nipae"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"
)

const syncPendingLimit = 10000

// ErrSyncKeyUnavailable lets a key-holder adapter distinguish a retryable
// signer failure from invalid ciphertext. This layer never retries on a timer.
var ErrSyncKeyUnavailable = errors.New("memory key holder unavailable")

type SyncApplyResult struct {
	Disposition string
	Incomplete  bool
}

type SyncReplicaStatus struct {
	Pending          int  `json:"pending"`
	UnboundWorkspace int  `json:"unbound_workspace"`
	Unverified       int  `json:"unverified"`
	Signer           int  `json:"signer"`
	Sealed           int  `json:"sealed"`
	Incomplete       bool `json:"incomplete"`
}

type SyncStoredEvent struct {
	Space string          `json:"space"`
	ID    string          `json:"event_id"`
	Kind  nostr.Kind      `json:"event_kind"`
	At    nostr.Timestamp `json:"created_at"`
	State string          `json:"disposition"`
	Event *nostr.Event    `json:"event,omitempty"`
}

type SyncRelayOutcome struct {
	Space    string     `json:"space"`
	EventID  string     `json:"event_id"`
	RelayURL string     `json:"relay_url"`
	Accepted bool       `json:"accepted"`
	Reason   string     `json:"reason,omitempty"`
	Attempts int        `json:"attempts"`
	DueAt    *time.Time `json:"due_at,omitempty"`
}

type SyncDevice struct {
	ID       string    `json:"device_id"`
	Space    string    `json:"space"`
	Label    string    `json:"label"`
	PairedAt time.Time `json:"paired_at"`
}

type syncStoredOperation struct {
	Space string         `json:"space"`
	ID    string         `json:"operation_id"`
	Order SyncEventOrder `json:"order"`
	Op    SyncOperation  `json:"operation"`
	Head  *SyncHead      `json:"head,omitempty"`
	// Keep the target and ordering fence after dropping a revoked body.
	HeadLineage string `json:"head_lineage,omitempty"`
	HeadVersion string `json:"head_version,omitempty"`
	// Keep only opaque dependency IDs after local erasure so a later session
	// erase can still request deletion of the original log events.
	ErasedRefs      []string `json:"erased_refs,omitempty"`
	DeferredRevokes []string `json:"deferred_revokes,omitempty"`
	MentionID       string   `json:"mention_local_id,omitempty"`
	State           string   `json:"state"`
}

func (o syncStoredOperation) tombstone() bool {
	return o.Head != nil && o.HeadLineage != "" && o.Head.Value == nil
}

type syncPendingDependency struct {
	Space   string `json:"space"`
	Missing string `json:"missing_object_id"`
	ID      string `json:"operation_id"`
}

// SyncReplicaStore is the local, transport-free receive boundary. Only the
// codec can submit decoded events; transport can inspect the held set and
// supply explicit signer/workspace availability notifications.
type SyncReplicaStore interface {
	SyncObjectStore
	syncTransaction(context.Context, MemorySpace, func(*syncReplica) error) error
	syncReceiveTransaction(context.Context, MemorySpace, func(*syncReplica) error) error
	syncLookupEvent(context.Context, MemorySpace, string) (string, bool, error)
	SyncEvents(context.Context, MemorySpace) ([]SyncStoredEvent, error)
	SyncReplicaStatus(context.Context, MemorySpace) (SyncReplicaStatus, error)
	RecordSyncOutcome(context.Context, MemorySpace, SyncRelayOutcome) error
	RecordSyncDevice(context.Context, MemorySpace, SyncDevice) error
	SyncOutcomes(context.Context, MemorySpace) ([]SyncRelayOutcome, error)
	SyncDevices(context.Context, MemorySpace) ([]SyncDevice, error)
}

func (c *MemorySyncCodec) replica() (SyncReplicaStore, error) {
	store, ok := c.Objects.(SyncReplicaStore)
	if !ok || !c.Space.valid() {
		return nil, &GraphUnavailableError{"memory sync apply"}
	}
	return store, nil
}

func (c *MemorySyncCodec) ApplyRemoteEvent(ctx context.Context, event nostr.Event, now time.Time) (SyncApplyResult, error) {
	return c.applyRemoteEvent(ctx, event, now, false)
}

// RetryHeldSyncEvents responds to a key-holder capability/connection change.
func (c *MemorySyncCodec) RetryHeldSyncEvents(ctx context.Context, now time.Time) error {
	store, err := c.replica()
	if err != nil {
		return err
	}
	events, err := store.SyncEvents(ctx, c.Space)
	if err != nil {
		return err
	}
	slices.SortFunc(events, func(a, b SyncStoredEvent) int {
		if a.At != b.At {
			if a.At < b.At {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, e := range events {
		if (e.State == "unverified" || e.State == "sealed") && e.Event != nil {
			if _, err := c.applyRemoteEvent(ctx, *e.Event, now, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// SyncWorkspaceMapped is called after the trusted workspace ledger commits.
func (c *MemorySyncCodec) SyncWorkspaceMapped(ctx context.Context, portableID string) error {
	if !syncUUID(portableID) {
		return ErrSyncIneligible
	}
	store, err := c.replica()
	if err != nil {
		return err
	}
	bindings, err := c.receiveBindings()
	if err != nil {
		return err
	}
	return store.syncReceiveTransaction(ctx, c.Space, func(r *syncReplica) error {
		r.bindings = bindings
		return r.run(ctx, c, r.waiters("workspace:"+portableID))
	})
}

func (c *MemorySyncCodec) applyRemoteEvent(ctx context.Context, event nostr.Event, now time.Time, retry bool) (SyncApplyResult, error) {
	store, err := c.replica()
	if err != nil {
		return SyncApplyResult{}, err
	}
	// Unauthenticated IDs must not poison the dedupe index: a signature is
	// not part of the event ID. Keep the invalid disposition without caching
	// an unauthenticated claim on a valid signer's ID.
	if event.PubKey != c.Space.Agent || !event.CheckID() || !event.VerifySignature() {
		return SyncApplyResult{Disposition: "invalid"}, nil
	}
	id := event.ID.Hex()
	var result SyncApplyResult
	state, seen, err := store.syncLookupEvent(ctx, c.Space, id)
	if err != nil {
		return result, err
	}
	if seen && !(retry && (state == "sealed" || state == "unverified")) {
		if b, ok := store.(*SQLiteBackend); ok {
			full, err := b.syncStagingFull(ctx, c.Space)
			return SyncApplyResult{state, full}, err
		}
		status, err := store.SyncReplicaStatus(ctx, c.Space)
		return SyncApplyResult{state, status.Incomplete}, err
	}

	item := syncStoredOperation{Space: c.Space.key(), ID: id, Order: SyncEventOrder{event.CreatedAt, event.ID}}
	e := SyncStoredEvent{Space: c.Space.key(), ID: id, Kind: event.Kind, At: event.CreatedAt, State: "invalid"}
	switch event.Kind {
	case cascadia.NIPAE_AGENT_ENGRAM:
		if c.RemoteKeyHolder && !retry {
			v := nipae.Validator{Agent: c.Space.Agent, Owner: c.Space.Owner}
			if _, err := c.validateSyncHead(v, event, now); err == nil {
				e.State = "sealed"
			}
			break
		}
		h, decodeErr := c.DecodeHead(ctx, event, now)
		switch {
		case errors.Is(decodeErr, ErrSyncKeyUnavailable):
			e.State = "sealed"
		case decodeErr == nil && !h.Verified:
			e.State = "unverified"
		case decodeErr == nil:
			item.Head = &h
			item.HeadLineage, item.HeadVersion = h.targets()
			e.State = "pending"
		}
	case cascadia.NIP78_APP_DATA_REGULAR:
		if c.RemoteKeyHolder && !retry {
			if c.validSyncLogEnvelope(event, now) {
				e.State = "sealed"
			}
			break
		}
		l, decodeErr := c.DecodeLog(ctx, event, now)
		switch {
		case errors.Is(decodeErr, ErrSyncKeyUnavailable):
			e.State = "sealed"
		case decodeErr == nil:
			item.Op = l.Operation
			item.ID = l.Operation.OperationID
			e.State = "pending"
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if e.State != "invalid" {
		e.Event = &event
	}
	var bindings syncReceiveBindings
	if e.State == "pending" && !item.tombstone() {
		bindings, err = c.receiveBindings()
		if err != nil && item.Op.Kind != "revoke" {
			return result, err
		}
	}
	err = store.syncReceiveTransaction(ctx, c.Space, func(r *syncReplica) error {
		if r.load != nil {
			r.load.event(id)
			r.load.operation(item.ID)
		}
		r.bindings = bindings
		result = SyncApplyResult{Incomplete: r.full()}
		if old, ok := r.events[id]; ok && !(retry && (old.State == "sealed" || old.State == "unverified")) {
			result.Disposition = old.State
			return nil
		}
		atLimit := r.full()
		trial := atLimit && r.load != nil && !item.tombstone() && item.Op.Kind != "revoke" && e.State == "pending" && r.ops[item.ID].ID == ""
		if atLimit && !trial && !r.canDrain(ctx, c, item, e.State) {
			result.Disposition = "incomplete"
			return nil
		}
		r.events[id] = e
		if c.RemoteKeyHolder {
			if r.load != nil {
				r.load.signerWork(id)
			}
			if !retry && e.State == "sealed" {
				r.graph.SyncSignerWork = append(r.graph.SyncSignerWork, syncSignerWork{ID: id, Space: c.Space.key(), EventID: id, At: time.Now().UTC(), Refs: []GraphWorkRef{{"sync_event", id}}})
			} else if retry && e.State != "sealed" && e.State != "unverified" {
				r.graph.SyncSignerWork = slices.DeleteFunc(r.graph.SyncSignerWork, func(w syncSignerWork) bool { return w.Space == c.Space.key() && w.EventID == id })
			}
			r.graph.indexSignerWork()
		}
		if e.State == "pending" {
			if prior, ok := r.ops[item.ID]; ok {
				// An operation UUID is immutable. A second signed envelope
				// can never apply it again or replace its ordering key.
				e.State = "invalid"
				if sameSyncOperation(prior.Op, item.Op) {
					e.State = "replaced"
				} else {
					e.Event = nil
				}
				r.events[id] = e
			} else {
				r.ops[item.ID] = item
				if err := r.run(ctx, c, []string{item.ID}); err != nil {
					return err
				}
			}
		}
		if trial && (len(r.pendingOps[item.ID]) != 0 || !r.load.drained()) {
			result = SyncApplyResult{"incomplete", true}
			return errSyncReceiveDeclined
		}
		result = SyncApplyResult{r.events[id].State, r.full()}
		return nil
	})
	return result, err
}

func sameSyncOperation(a, b SyncOperation) bool {
	if a.OperationID == "" || a.OperationID != b.OperationID || a.ObjectID != b.ObjectID || a.Kind != b.Kind || a.CreatedAt != b.CreatedAt || !slices.Equal(a.Predecessors, b.Predecessors) {
		return false
	}
	var x, y any
	return json.Unmarshal(a.Body, &x) == nil && json.Unmarshal(b.Body, &y) == nil && string(mustSyncJSON(x)) == string(mustSyncJSON(y))
}

func mustSyncJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	} // Closed, JSON-validated sync values only.
	return b
}

type syncReplica struct {
	load           *sqliteSyncReceive
	pendingBase    int // Unloaded pending operations in the SQLite receive transaction.
	wakeExtra      []string
	mentionAliases map[string]string
	space          MemorySpace
	bindings       syncReceiveBindings
	graph          *jsonGraphSnapshot
	events         map[string]SyncStoredEvent
	ops            map[string]syncStoredOperation
	pending        map[string]map[string]bool // dependency → operation IDs
	pendingOps     map[string][]string
	objects        map[SyncRef]SyncObject
}

func newSyncReplica(space MemorySpace, s *jsonGraphSnapshot) *syncReplica {
	r := &syncReplica{space: space, graph: s, events: map[string]SyncStoredEvent{}, ops: map[string]syncStoredOperation{}, pending: map[string]map[string]bool{}, pendingOps: map[string][]string{}, objects: map[SyncRef]SyncObject{}}
	r.mentionAliases = map[string]string{}
	key := space.key()
	for _, e := range s.SyncEvents {
		if e.Space == key {
			r.events[e.ID] = e
		}
	}
	for _, o := range s.SyncOperations {
		if o.Space == key {
			r.ops[o.ID] = o
			if o.MentionID != "" {
				r.mentionAliases[o.Op.ObjectID] = o.MentionID
			}
		}
	}
	for _, p := range s.SyncPending {
		if p.Space == key {
			r.addPending(p.ID, p.Missing)
		}
	}
	for _, o := range s.SyncObjects {
		if o.Space == key {
			r.objects[SyncRef{o.Kind, o.ObjectID}] = o
		}
	}
	return r
}

func (r *syncReplica) full() bool { return r.pendingBase+len(r.pendingOps) >= syncPendingLimit }

func (r *syncReplica) status() SyncReplicaStatus {
	s := SyncReplicaStatus{Pending: len(r.pendingOps), Incomplete: r.full()}
	for _, deps := range r.pendingOps {
		if slices.ContainsFunc(deps, func(k string) bool { return strings.HasPrefix(k, "workspace:") }) {
			s.UnboundWorkspace++
		}
	}
	for _, w := range r.graph.SyncSignerWork {
		if w.Space == r.space.key() && w.EventID == "" {
			s.Signer++
		}
	}
	for _, e := range r.events {
		switch e.State {
		case "unverified":
			s.Unverified++
		case "sealed":
			s.Sealed++
		}
	}
	return s
}

func (r *syncReplica) waiters(key string) []string {
	if r.load != nil {
		r.load.waiters(key)
	}
	return slices.Sorted(maps.Keys(r.pending[key]))
}
func (r *syncReplica) addPending(id, key string) {
	if r.pending[key] == nil {
		r.pending[key] = map[string]bool{}
	}
	if !r.pending[key][id] {
		r.pending[key][id] = true
		r.pendingOps[id] = append(r.pendingOps[id], key)
	}
}
func (r *syncReplica) clearPending(id string) {
	for _, key := range r.pendingOps[id] {
		delete(r.pending[key], id)
		if len(r.pending[key]) == 0 {
			delete(r.pending, key)
		}
	}
	delete(r.pendingOps, id)
}

// Redaction keeps ordering, dedupe and opaque dependency identity, not
// payload. Senders use it without applying the revoke to their local graph.
func (r *syncReplica) redact(o syncStoredOperation) {
	r.clearPending(o.ID)
	id := o.Order.ID.Hex()
	e := r.events[id]
	e.State, e.Event = "applied", nil
	r.events[id] = e
	r.graph.revokeWork(map[GraphWorkRef]bool{{"sync_event", id}: true})
	if o.HeadVersion == "" && o.Head != nil {
		_, o.HeadVersion = o.Head.targets()
	}
	o.ErasedRefs = o.references()
	o.Head, o.Op.Body, o.State = nil, nil, "revoked"
	r.ops[o.ID] = o
}

func syncLocalID(space, kind, id string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("metiq-memory:"+space+":"+kind+":"+id)).String()
}

func (r *syncReplica) mapped(kind, id string) string {
	if id == "" {
		return ""
	}
	if r.load != nil {
		r.load.object(kind, id)
	}
	if kind == "mention" && r.mentionAliases[id] != "" {
		return r.mentionAliases[id]
	}
	if o, ok := r.objects[SyncRef{kind, id}]; ok {
		return o.LocalID
	}
	return syncLocalID(r.space.key(), kind, id)
}

func (r *syncReplica) mapObject(kind, id, address, workspace string) error {
	q := SyncObjectRequest{Space: r.space, Kind: kind, ObjectID: id, Address: address, WorkspaceID: workspace}
	ref := SyncRef{kind, id}
	if r.load != nil {
		r.load.object(kind, id)
	}
	o, err := q.resolve(r.objects[ref])
	if err == nil {
		r.objects[ref] = o
	}
	return err
}

func (r *syncReplica) denied(kind, id string) bool {
	return r.graph.denials[[2]string{kind, id}] || r.load != nil && r.load.denial("", kind, id)
}
func (r *syncReplica) scopedDenied(part, kind, id string) bool {
	return r.denied(kind, id) || r.graph.scopedDenied[[3]string{part, kind, id}] || r.load != nil && r.load.denial(part, kind, id)
}
func (r *syncReplica) wireDenied(id string) bool {
	return r.denied("replica_object", syncLocalID(r.space.key(), "deny", id))
}

func (r *syncReplica) run(ctx context.Context, c *MemorySyncCodec, queue []string) error {
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := queue[0]
		queue = queue[1:]
		if r.load != nil {
			r.load.operation(id)
			if err := r.load.err; err != nil {
				return err
			}
		}
		o, ok := r.ops[id]
		if !ok || o.State != "" && o.State != "pending" {
			continue
		}
		wake, err := r.apply(c, o)
		if err != nil {
			return err
		}
		wake = append(wake, r.wakeExtra...)
		r.wakeExtra = nil
		for _, key := range wake {
			queue = append(queue, r.waiters(key)...)
		}
	}
	return nil
}

func (r *syncReplica) finish(o syncStoredOperation, state string, deps []string) {
	r.clearPending(o.ID)
	eventID := o.Order.ID.Hex()
	e := r.events[eventID]
	switch state {
	case "invalid":
		e.State = "invalid"
		e.Event = nil
		delete(r.ops, o.ID)
	case "pending":
		e.State = "pending"
		for _, dep := range deps {
			r.addPending(o.ID, dep)
		}
		o.State = state
		r.ops[o.ID] = o
	case "revoked":
		r.redact(o)
		// Immutable dependent objects cannot arrive again with different
		// evidence. Release waiters on the object as well as the operation.
		switch o.Op.Kind {
		case "mention", "version", "assignment", "entity_decision":
			r.addReplicaDenial(syncLocalID(r.space.key(), "deny", o.Op.ObjectID), time.Unix(int64(o.Order.At), 0).UTC())
			r.wakeExtra = append(r.wakeExtra, o.Op.ObjectID)
		}
		r.wakeExtra = append(r.wakeExtra, "op:"+o.ID)
		if o.HeadLineage != "" {
			r.refreshHead(o.HeadLineage)
		}
		return
	default:
		o.State = state
		r.ops[o.ID] = o
		e.State = "applied"
		if state == "conflict" && o.Head != nil {
			e.State = "replaced"
		}
	}
	r.events[eventID] = e
}
