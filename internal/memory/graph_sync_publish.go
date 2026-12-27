package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"metiq/internal/nostr/nipae"
	"metiq/internal/store/state"
)

type syncPublishing struct {
	codec *MemorySyncCodec
	wake  func()
}

// EnableGraphSyncPublishing binds the same authority for the transactional
// sender and receiver. The callback only signals a commit; it must not read
// the authority while its writer lock is held.
func EnableGraphSyncPublishing(ctx context.Context, store Store, codec *MemorySyncCodec, wake func()) (SyncReplicaStore, func(), error) {
	replica, ok := graphAuthority(store).(SyncReplicaStore)
	if !ok {
		return nil, nil, &GraphUnavailableError{"memory replication authority"}
	}
	if wake == nil {
		wake = func() {}
	}
	codec.Objects = replica
	p := &syncPublishing{codec: codec, wake: wake}
	switch a := replica.(type) {
	case *SQLiteBackend:
		a.mu.Lock()
		if err := p.initialSQLite(ctx, a); err != nil {
			a.mu.Unlock()
			return nil, nil, err
		}
		a.syncPublisher = p
		a.mu.Unlock()
		return replica, func() {
			a.mu.Lock()
			if a.syncPublisher == p {
				a.syncPublisher = nil
			}
			a.mu.Unlock()
		}, nil
	case *JSONGraph:
		a.writer.Lock()
		if err := p.initialJSON(ctx, a); err != nil {
			a.writer.Unlock()
			return nil, nil, err
		}
		a.syncPublisher = p
		a.writer.Unlock()
		return replica, func() {
			a.writer.Lock()
			if a.syncPublisher == p {
				a.syncPublisher = nil
			}
			a.writer.Unlock()
		}, nil
	}
	return nil, nil, &GraphUnavailableError{"memory replication authority"}
}

type syncDraft struct{ s *jsonGraphSnapshot }

func (d syncDraft) lookupSyncObject(_ context.Context, q SyncObjectRequest) (SyncObject, bool, error) {
	i := findSyncObject(q, d.s.SyncObjects)
	if i < 0 {
		return SyncObject{}, false, nil
	}
	return d.s.SyncObjects[i], true, nil
}

func (d syncDraft) MapSyncObject(ctx context.Context, q SyncObjectRequest) (SyncObject, error) {
	if !q.valid() {
		return SyncObject{}, ErrSyncIneligible
	}
	if q.ObjectID != "" && d.s.denials[[2]string{"replica_object", syncLocalID(q.Space.key(), "deny", q.ObjectID)}] {
		return SyncObject{}, ErrSyncIneligible
	}
	i := findSyncObject(q, d.s.SyncObjects)
	var old SyncObject
	if i >= 0 {
		old = d.s.SyncObjects[i]
	}
	next, err := q.resolve(old)
	if err != nil {
		return SyncObject{}, err
	}
	if i < 0 {
		d.s.SyncObjects = append(d.s.SyncObjects, next)
	} else {
		d.s.SyncObjects[i] = next
	}
	return next, nil
}

func (d syncDraft) lookupSyncPublication(_ context.Context, space, id string) (syncPublication, bool, error) {
	for _, v := range d.s.SyncPublications {
		if v.Space == space && v.OperationID == id {
			return v, true, nil
		}
	}
	return syncPublication{}, false, nil
}

func (d syncDraft) rememberSyncPublication(ctx context.Context, p syncPublication) (syncPublication, error) {
	v, ok, err := d.lookupSyncPublication(ctx, p.Space, p.OperationID)
	if err != nil {
		return v, err
	}
	if ok {
		if p.Digest != v.Digest {
			return v, ErrGraphConflict
		}
		return v, nil
	}
	d.s.SyncPublications = append(d.s.SyncPublications, p)
	return p, nil
}

func (p *syncPublishing) codecFor(s *jsonGraphSnapshot) *MemorySyncCodec {
	c := p.codec
	draft := &MemorySyncCodec{Space: c.Space, Keys: c.Keys, Objects: syncDraft{s}, Workspaces: c.Workspaces, ConfiguredWorkspaces: c.ConfiguredWorkspaces, LocalAgentID: c.LocalAgentID}
	draft.canDerive.Store(c.RemoteKeyHolder || c.canDerive.Load())
	return draft
}

func (d syncDraft) putEvent(ctx context.Context, c *MemorySyncCodec, e nostr.Event, now time.Time) (bool, error) {
	for _, old := range d.s.SyncEvents {
		if old.Space == c.Space.key() && old.ID == e.ID.Hex() {
			return false, nil
		}
	}
	op := syncStoredOperation{Space: c.Space.key(), ID: e.ID.Hex(), Order: SyncEventOrder{e.CreatedAt, e.ID}, State: "applied"}
	switch e.Kind {
	case cascadia.NIPAE_AGENT_ENGRAM:
		head, err := c.DecodeHead(ctx, e, now)
		if err != nil {
			return false, err
		}
		op.Head = &head
		op.HeadLineage, op.HeadVersion = head.targets()
	case cascadia.NIP78_APP_DATA_REGULAR:
		l, err := c.DecodeLog(ctx, e, now)
		if err != nil {
			return false, err
		}
		op.ID, op.Op = l.Operation.OperationID, l.Operation
	case nostr.KindDeletion:
		if _, ok := c.syncDeletionTarget(e); !ok {
			return false, ErrSyncIneligible
		}
		d.s.SyncEvents = append(d.s.SyncEvents, SyncStoredEvent{Space: c.Space.key(), ID: e.ID.Hex(), Kind: e.Kind, At: e.CreatedAt, State: "applied", Event: &e})
		return true, nil
	default:
		return false, ErrSyncIneligible
	}
	d.s.SyncEvents = append(d.s.SyncEvents, SyncStoredEvent{Space: c.Space.key(), ID: e.ID.Hex(), Kind: e.Kind, At: e.CreatedAt, State: "applied", Event: &e})
	d.s.SyncOperations = append(d.s.SyncOperations, op)
	return true, nil
}

func (d syncDraft) priorHead(ctx context.Context, c *MemorySyncCodec, localID string) (*nostr.Event, error) {
	kind := "lineage"
	if localID == nipae.CoreSlug {
		kind = "core"
	}
	m, ok, err := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: kind, LocalID: localID})
	if !ok || err != nil || m.Address == "" {
		return nil, err
	}
	var best *nostr.Event
	for _, item := range d.s.SyncEvents {
		e := item.Event
		if item.Space != c.Space.key() || e == nil || (item.State != "applied" && item.State != "replaced") || e.Kind != cascadia.NIPAE_AGENT_ENGRAM || !exactSyncTags(e.Tags, syncHeadTags(m.Address, c.Space.Owner)) {
			continue
		}
		if best == nil || (SyncEventOrder{e.CreatedAt, e.ID}).laterThan(SyncEventOrder{best.CreatedAt, best.ID}) {
			best = e
		}
	}
	return best, nil
}

func syncRecordIn(s *jsonGraphSnapshot, id string, actor GraphActor) SyncRecordInput {
	r := s.Records[id]
	l := s.Lineages[r.LineageID]
	return SyncRecordInput{Record: r, Lineage: l,
		Durable: actor.Admin && actor.ManualOperator && syncDurableRecord(r),
		Local:   SyncLocalState{Forgotten: s.forgotten[r.Source.SessionID], Denied: s.denials[[2]string{"record", id}] || s.denials[[2]string{"lineage", l.ID}] || s.scopedDenied[[3]string{l.PartitionKey, "record", id}] || s.scopedDenied[[3]string{l.PartitionKey, "lineage", l.ID}], Tombstoned: r.DeletedAt != nil || l.RetiredAt != nil},
	}
}

func syncDurableRecord(r MemoryRecord) bool {
	// Pin is an independent eligibility class. Counting it as durability
	// would make a pinned-only publication survive an unpin.
	r.Pinned = false
	return isDurableMemory(r)
}

func (p *syncPublishing) initialSQLite(ctx context.Context, a *SQLiteBackend) error {
	if p.codec.RemoteKeyHolder {
		return nil
	}
	return p.flushSQLiteRevocations(ctx, a)
}

func (p *syncPublishing) initialJSON(ctx context.Context, a *JSONGraph) error {
	if p.codec.RemoteKeyHolder {
		return nil
	}
	return p.flushJSONRevocations(ctx, a)
}

func (p *syncPublishing) commitWork(ctx context.Context, s *jsonGraphSnapshot, receipt GraphReceipt, actor GraphActor, forget syncForget) (bool, error) {
	if p.codec.RemoteKeyHolder {
		return p.stageSigner(ctx, s, receipt, actor, forget)
	}
	return p.produce(ctx, s, receipt, actor, forget)
}

func (p *syncPublishing) produce(ctx context.Context, s *jsonGraphSnapshot, receipt GraphReceipt, actor GraphActor, forget syncForget) (bool, error) {
	d := syncDraft{s}
	c := p.codecFor(s)
	now := actor.Now
	if now.IsZero() {
		now = time.Now()
	}
	previousObjects := s.SyncObjects
	changed, err := revokePublications(ctx, s, c, receipt, actor, now, forget)
	if err != nil || forget.localOnly {
		return changed, err
	}
	heads := map[string]bool{}
	for _, change := range receipt.Changed {
		if change.After == nil {
			continue
		}
		switch change.Kind {
		case "lineage":
			heads[change.ID] = true
		case "record":
			in := syncRecordIn(s, change.ID, actor)
			if in.Record.ID == "" {
				continue
			}
			if in.Lineage.HeadRecordID != in.Record.ID {
				if p.codec.RemoteKeyHolder {
					opID := syncVersionOperationID(d, c, in.Record.ID)
					_, exists, err := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "operation", LocalID: opID})
					if err != nil {
						return false, err
					}
					if !exists {
						event, err := c.BuildVersionLog(ctx, SyncLogInput{ID: opID, CreatedAt: now}, in, now)
						if !p.skipOversize(err) && !errors.Is(err, ErrSyncIneligible) {
							if err != nil {
								return false, err
							}
							more, err := d.putEvent(ctx, c, event, now)
							if err != nil {
								return false, err
							}
							changed = changed || more
						}
					}
				}
				continue
			}
			heads[in.Lineage.ID] = true
		}
	}
	for id := range heads {
		in := syncRecordIn(s, s.Lineages[id].HeadRecordID, actor)
		if in.Record.ID == "" {
			continue
		}
		_, exists, err := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "operation", LocalID: syncVersionOperationID(d, c, in.Record.ID)})
		if err != nil {
			return false, err
		}
		if !exists {
			ev, err := c.BuildVersionLog(ctx, SyncLogInput{ID: syncVersionOperationID(d, c, in.Record.ID), CreatedAt: now}, in, now)
			if p.skipOversize(err) {
				continue
			}
			if err != nil && !errors.Is(err, ErrSyncIneligible) {
				return false, err
			}
			if err == nil {
				more, err := d.putEvent(ctx, c, ev, now)
				if err != nil {
					return false, err
				}
				changed = changed || more
			}
		}
		prior, err := d.priorHead(ctx, c, id)
		if err != nil {
			return false, err
		}
		if prior != nil {
			old, err := c.DecodeHead(ctx, *prior, now)
			if err != nil {
				return false, err
			}
			m, _, err := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "version", LocalID: in.Record.ID})
			if err != nil {
				return false, err
			}
			if old.Record != nil {
				latest, _ := newSyncReplica(c.Space, s).latestPin(old.Record.LineageID, old.Order)
				pinned := old.Record.Eligibility.Pinned
				if latest.Order.laterThan(old.Order) {
					pinned = latest.Pinned
				}
				if pinned != in.Lineage.Pinned {
					at := time.Unix(max(now.Unix(), int64(latest.Order.At)+1), 0)
					id := fmt.Sprintf("pin:%s:%s", in.Lineage.ID, latest.Order.ID.Hex())
					ev, err := c.BuildLineageLog(ctx, SyncLogInput{ID: id, CreatedAt: at}, in, now, prior)
					if err != nil && !errors.Is(err, ErrSyncIneligible) {
						return false, err
					}
					if err == nil {
						more, err := d.putEvent(ctx, c, ev, now)
						if err != nil {
							return false, err
						}
						changed = changed || more
					}
				}
				if old.Record.VersionID == m.ObjectID && pinned == in.Lineage.Pinned {
					continue
				}
			}
		}
		ev, err := c.BuildHead(ctx, in, now, prior)
		if errors.Is(err, ErrSyncIneligible) || p.skipOversize(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		more, err := d.putEvent(ctx, c, ev, now)
		if err != nil {
			return false, err
		}
		changed = changed || more
	}
	if changed {
		receipt.Changed = append(slices.Clone(receipt.Changed), syncSurvivingObjects(s, c.Space, previousObjects)...)
	}
	graphChanged, err := p.produceGraph(ctx, s, c, receipt, actor, now)
	return changed || graphChanged, err
}

func sqliteSyncPublishSnapshot(ctx context.Context, b *SQLiteBackend, tx *sql.Tx, space MemorySpace) (*jsonGraphSnapshot, error) {
	s, err := b.durableSnapshot(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := sqliteSyncLedger(ctx, tx, space, s); err != nil {
		return nil, err
	}
	s.SyncPublications, err = syncReadRows(ctx, tx, space.key(), `SELECT space,operation_id,digest,event_json FROM memory_graph_sync_publications WHERE space=?`, func(row graphRow) (v syncPublication, err error) {
		var raw []byte
		if err = row.Scan(&v.Space, &v.OperationID, &v.Digest, &raw); err == nil {
			err = json.Unmarshal(raw, &v.Event)
		}
		return
	})
	return s, err
}

func writeSyncPublicationDraft(ctx context.Context, tx *sql.Tx, space MemorySpace, old, next *jsonGraphSnapshot) error {
	if err := dropSQLiteWorkRefs(ctx, tx, next.revokedWorkRefs); err != nil {
		return err
	}
	if err := writeSQLiteSignerWork(ctx, tx, old.SyncSignerWork, next.SyncSignerWork); err != nil {
		return err
	}
	if err := writeSQLiteSyncLedger(ctx, tx, newSyncReplica(space, old), newSyncReplica(space, next)); err != nil {
		return err
	}
	prior := make(map[string]bool, len(old.SyncPublications))
	for _, p := range old.SyncPublications {
		prior[p.OperationID] = true
	}
	for _, p := range next.SyncPublications {
		if prior[p.OperationID] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_graph_sync_publications(space,operation_id,digest,event_json) VALUES (?,?,?,?)`, p.Space, p.OperationID, p.Digest, string(mustSyncJSON(p.Event))); err != nil {
			return err
		}
	}
	for _, d := range next.Denials[len(old.Denials):] {
		if _, err := tx.ExecContext(ctx, `INSERT INTO memory_graph_denials(kind,id,created_at) VALUES (?,?,?)`, d.Kind, d.ID, d.CreatedAt.UnixMilli()); err != nil {
			return err
		}
	}
	return nil
}

func (p *syncPublishing) sqliteCommit(e *sqliteGraphExecutor) (bool, error) {
	if len(e.receipt.Changed) == 0 && len(e.syncForget.records) == 0 {
		return false, nil
	}
	space := p.codec.Space
	s, err := sqliteSyncPublishSnapshot(e.ctx, e.backend, e.tx, space)
	if err != nil {
		return false, err
	}
	next := s.copy()
	changed, err := p.commitWork(e.ctx, next, e.receipt, e.actor, e.syncForget)
	if err != nil || !changed {
		return changed, err
	}
	return true, writeSyncPublicationDraft(e.ctx, e.tx, space, s, next)
}

func (p *syncPublishing) refreshCore(ctx context.Context, s *jsonGraphSnapshot, agent state.AgentConfig) (bool, error) {
	d := syncDraft{s}
	local := p.codecFor(s)
	now := time.Now()
	prior, err := d.priorHead(ctx, local, nipae.CoreSlug)
	if err != nil {
		return false, err
	}
	ev, err := local.RefreshCore(ctx, agent, now, prior)
	if err != nil || ev == nil {
		return false, err
	}
	return d.putEvent(ctx, local, *ev, now)
}

// RefreshSyncCore signs and commits the configured core.
func (c *MemorySyncCodec) RefreshSyncCore(ctx context.Context, agent state.AgentConfig) error {
	p := syncPublishing{codec: c}
	refresh := func(s *jsonGraphSnapshot) (bool, error) { return p.refreshCore(ctx, s, agent) }
	switch a := c.Objects.(type) {
	case *SQLiteBackend:
		a.mu.Lock()
		defer a.mu.Unlock()
		tx, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		old, err := sqliteSyncPublishSnapshot(ctx, a, tx, c.Space)
		if err != nil {
			return err
		}
		next := old.copy()
		changed, err := refresh(next)
		if err != nil || !changed {
			return err
		}
		if err := writeSyncPublicationDraft(ctx, tx, c.Space, old, next); err != nil {
			return err
		}
		return tx.Commit()
	case *JSONGraph:
		a.writer.Lock()
		defer a.writer.Unlock()
		old := a.current.Load()
		if old == nil {
			return &GraphUnavailableError{"memory replication authority"}
		}
		next := old.copy()
		changed, err := refresh(next)
		if err != nil || !changed {
			return err
		}
		next.Generation++
		return a.commit(ctx, next)
	}
	return &GraphUnavailableError{"memory replication authority"}
}

func (c *MemorySyncCodec) CanRepublishSyncEvent(ctx context.Context, e nostr.Event, now time.Time) (bool, error) {
	store, err := c.replica()
	if err != nil {
		return false, err
	}
	var ok bool
	err = store.syncTransaction(ctx, c.Space, func(r *syncReplica) error {
		check := func(kind, id string) bool {
			m := r.objects[SyncRef{kind, id}]
			if m.Revoked || m.LocalID == "" || r.wireDenied(id) {
				return false
			}
			if kind == "lineage" {
				id = r.graph.Lineages[m.LocalID].HeadRecordID
			} else {
				id = m.LocalID
			}
			input := syncRecordIn(r.graph, id, GraphActor{})
			return input.Record.ID != "" && !input.Local.Forgotten && !input.Local.Denied && !input.Local.Tombstoned
		}
		record := func(b *SyncRecordBody, head bool) bool {
			if b == nil || !check("version", b.VersionID) || !check("lineage", b.LineageID) {
				return false
			}
			version := r.objects[SyncRef{"version", b.VersionID}]
			input := syncRecordIn(r.graph, version.LocalID, GraphActor{})
			if head && input.Lineage.HeadRecordID != version.LocalID {
				return false
			}
			return publishedRecordEligible(c, input, b)
		}
		switch e.Kind {
		case cascadia.NIPAE_AGENT_ENGRAM:
			var h SyncHead
			if c.RemoteKeyHolder {
				if o := r.ops[e.ID.Hex()]; o.Head != nil && o.State == "applied" {
					h = *o.Head
				}
			} else {
				var err error
				h, err = c.DecodeHead(ctx, e, now)
				if err != nil {
					return nil
				}
			}
			if !h.Verified {
				return nil
			}
			if h.Slug == nipae.CoreSlug {
				ok = true
				return nil
			}
			if h.Value == nil {
				ok = r.events[e.ID.Hex()].State == "applied" && r.events[e.ID.Hex()].Event != nil
				return nil
			}
			ok = record(h.Record, true)
		case nostr.KindDeletion:
			if target, valid := c.syncDeletionTarget(e); valid {
				ok = r.events[e.ID.Hex()].Event != nil && r.events[target].Kind == cascadia.NIP78_APP_DATA_REGULAR && r.events[target].Event == nil
			}
		case cascadia.NIP78_APP_DATA_REGULAR:
			var l SyncLog
			var err error
			if c.RemoteKeyHolder {
				for _, o := range r.ops {
					if o.Order.ID == e.ID && o.State == "applied" {
						l.Operation = o.Op
						l.Body, err = decodeSyncLogBody(o.Op.Kind, o.Op.Body)
						break
					}
				}
			} else {
				l, err = c.DecodeLog(ctx, e, now)
			}
			if err != nil || l.Body == nil {
				return nil
			}
			switch b := l.Body.(type) {
			case *SyncVersion:
				ok = record(&b.Record, false)
			case *SyncLineage:
				ok = check("lineage", l.Operation.ObjectID)
			case *SyncRevoke:
				ok = true // Carry an existing valid deny, never author one here.
			default:
				part, err := c.ResolvePartition(l.Body.binding())
				if err != nil || r.revokedOperation(syncStoredOperation{Op: l.Operation}, l.Body) {
					return nil
				}
				missing := map[string]bool{}
				err = l.Body.refs(func(kind string, id *string) error { return r.checkDependency(part, kind, *id, missing) })
				ok = err == nil && len(missing) == 0
			}
		}
		return nil
	})
	return ok, err
}

func (p *syncPublishing) produceGraph(ctx context.Context, s *jsonGraphSnapshot, c *MemorySyncCodec, receipt GraphReceipt, actor GraphActor, now time.Time) (bool, error) {
	d := syncDraft{s}
	eligibleRecord := func(id, part string) bool {
		in := syncRecordIn(s, id, actor)
		if in.Record.PartitionKey != part {
			return false
		}
		if publishedRecordEligible(c, in, nil) {
			return true
		}
		m, _, _ := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "version", LocalID: id})
		for _, o := range s.SyncOperations {
			if o.Space == c.Space.key() && o.Op.Kind == "version" && o.Op.ObjectID == m.ObjectID {
				if b, err := decodeSyncLogBody(o.Op.Kind, o.Op.Body); err == nil {
					return publishedRecordEligible(c, in, &b.(*SyncVersion).Record)
				}
			}
		}
		return false
	}
	eligibleMention := func(id, part string) bool {
		m := s.Mentions[id]
		return m.ID != "" && eligibleRecord(m.RecordID, part)
	}
	check := func(_ context.Context, ref SyncRef, part string) error {
		eligible := false
		switch ref.Kind {
		case "version":
			eligible = eligibleRecord(ref.ID, part)
		case "lineage":
			eligible = eligibleRecord(s.Lineages[ref.ID].HeadRecordID, part)
		case "mention":
			eligible = eligibleMention(ref.ID, part)
		case "link":
			eligible = s.Links[ref.ID].PartitionKey == part
		case "entity_decision":
			eligible = s.Decisions[ref.ID].PartitionKey == part
		case "assignment":
			eligible = eligibleMention(s.Assignments[ref.ID].MentionID, part)
		case "entity":
			if s.Entities[ref.ID].PartitionKey == part {
				for _, m := range s.Mentions {
					if s.Assignments[m.HeadAssignmentID].EntityID == ref.ID && eligibleMention(m.ID, part) {
						eligible = true
						break
					}
				}
			}
		}
		if !eligible {
			return ErrSyncIneligible
		}
		if ref.Kind == "mention" || ref.Kind == "assignment" || ref.Kind == "entity_decision" {
			for _, e := range s.Evidence {
				if e.ObjectKind == ref.Kind && e.RevisionID == ref.ID && !eligibleRecord(e.RecordID, part) {
					return ErrSyncIneligible
				}
			}
		}
		return nil
	}
	partition := func(key string) (SyncPartition, error) {
		var fields []string
		if len(key) < 4 || key[:4] != "mg1:" || json.Unmarshal([]byte(key[4:]), &fields) != nil || len(fields) == 0 {
			return SyncPartition{}, ErrSyncIneligible
		}
		return c.outboundPartition(key, fields[0])
	}
	seen := map[string]bool{}
	changed := false
	emit := func(id, rev string, body syncLogBody) error {
		// Structural mutations can mention a revision more than once in a receipt.
		opID := body.kind() + ":" + rev + syncObjectLifetime(s, c.Space, body.kind(), id)
		if seen[opID] {
			return nil
		}
		seen[opID] = true
		if _, ok, err := d.lookupSyncObject(ctx, SyncObjectRequest{Space: c.Space, Kind: "operation", LocalID: opID}); ok || err != nil {
			return err
		}
		ev, err := c.BuildGraphLog(ctx, SyncLogInput{ID: opID, CreatedAt: now}, id, body, check, now)
		if errors.Is(err, ErrSyncIneligible) || errors.Is(err, ErrSyncDependency) || p.skipOversize(err) {
			return nil
		}
		if err != nil {
			return err
		}
		more, err := d.putEvent(ctx, c, ev, now)
		changed = changed || more
		return err
	}
	for _, delta := range receipt.Changed {
		id := delta.ID
		var err error
		switch delta.Kind {
		case "link":
			l := s.Links[id]
			rev := s.LinkRevisions[l.HeadRevisionID]
			if rev.Taint.ExternalTool || rev.Taint.Network || rev.State != LinkActive && rev.State != LinkRemoved {
				continue
			}
			class := "reviewed"
			source := rev.Provenance.SourceClass
			switch source {
			case GraphSourceOperator, GraphSourceAgent:
				class = "explicit"
			case GraphSourceLineage, GraphSourceReflection, GraphSourcePromotion:
				class = "structural"
			}
			part, e := partition(l.PartitionKey)
			if e != nil {
				continue
			}
			evidence := make([]string, 0, len(rev.Provenance.Evidence))
			for _, v := range s.Evidence {
				if v.ObjectKind == "link" && v.RevisionID == rev.RevisionID {
					evidence = append(evidence, v.RecordID)
				}
			}
			slices.Sort(evidence)
			err = emit(id, rev.RevisionID, &SyncLink{Partition: part, Kind: l.Kind, SourceLineageID: l.SrcLineageID, TargetLineageID: l.DstLineageID, Evidence: slices.Compact(evidence), Confidence: rev.Confidence, State: rev.State, Class: class, Producer: source})
		case "entity":
			e := s.Entities[id]
			part, err := partition(e.PartitionKey)
			if err != nil {
				continue
			}
			aliases := make([]SyncAlias, 0)
			for _, m := range s.Mentions {
				if s.Assignments[m.HeadAssignmentID].EntityID == id && eligibleMention(m.ID, e.PartitionKey) {
					aliases = append(aliases, SyncAlias{MentionID: m.ID, Label: m.Label})
				}
			}
			slices.SortFunc(aliases, func(a, b SyncAlias) int { return strings.Compare(a.MentionID, b.MentionID) })
			if len(aliases) == 0 {
				continue
			}
			key := fmt.Sprintf("%s:%x", id, sha256.Sum256(mustSyncJSON(aliases)))
			if err := emit(id, key, &SyncEntity{Partition: part, Kind: e.Kind, Aliases: aliases}); err != nil {
				return false, err
			}
		case "mention":
			m := s.Mentions[id]
			rec := s.Records[m.RecordID]
			part, e := partition(rec.PartitionKey)
			if e != nil {
				continue
			}
			err = emit(id, id, &SyncMention{Partition: part, VersionID: rec.ID, Kind: m.Kind, Label: m.Label, ByteStart: m.ByteStart, ByteEnd: m.ByteEnd, Confidence: m.Confidence})
		case "assignment":
			m := s.Mentions[id]
			v := s.Assignments[m.HeadAssignmentID]
			if v.DecisionID != "" {
				continue
			} // Emitted once with its entire decision.
			part, e := partition(s.Records[m.RecordID].PartitionKey)
			if e != nil {
				continue
			}
			err = emit(v.RevisionID, v.RevisionID, &SyncAssignment{Partition: part, MentionID: m.ID, EntityID: v.EntityID})
		case "entity_decision":
			decision := s.Decisions[id]
			part, e := partition(decision.PartitionKey)
			if e != nil {
				continue
			}
			v := &SyncDecision{Partition: part, Operation: decision.Operation}
			for _, ch := range decision.Changes {
				a := ch.After
				v.Changes = append(v.Changes, SyncDecisionChange{AssignmentID: a.RevisionID, MentionID: a.MentionID, EntityID: a.EntityID})
			}
			err = emit(id, id, v)
		}
		if err != nil {
			return false, err
		}
	}
	return changed, nil
}

// Oversize publications cannot cross the signer/profile wire limit. Reuse
// the local authority without truncating data or rolling back the mutation.
func (p *syncPublishing) skipOversize(err error) bool {
	if errors.Is(err, nipae.ErrPlaintextTooLarge) {
		p.codec.oversize.Store(true)
		return true
	}
	return false
}

func (c *MemorySyncCodec) SyncOversizePublication() bool { return c.oversize.Load() }
