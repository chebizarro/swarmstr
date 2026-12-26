package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const jsonGraphSchemaVersion = 3

// JSONGraphDurabilityError means rename committed the visible snapshot, but
// syncing its directory failed. The caller cannot assume either rollback or
// crash durability. Retrying the same immutable mutation is safe.
type JSONGraphDurabilityError struct{ Err error }

func (e *JSONGraphDurabilityError) Error() string {
	return "JSON graph committed but directory sync failed: " + e.Err.Error()
}
func (e *JSONGraphDurabilityError) Unwrap() error { return e.Err }

// JSONGraph is a local authority, not the lexical JSON Index. Its file is
// committed before a new immutable view becomes visible to readers.
type JSONGraph struct {
	graphCommits       graphCommitSink
	syncPublisher      *syncPublishing // guarded by writer
	path               string
	writer             graphWriterLock // serializes commits and Close; readers never take it
	lock               *os.File
	current            atomic.Pointer[jsonGraphSnapshot]
	projectionWake     MaintenanceWakeup
	markdownWake       MaintenanceWakeup
	enrichmentWake     MaintenanceWakeup
	enrichmentEnabled  bool
	curationWake       MaintenanceWakeup
	curationDisabled   bool
	durableWorkEnabled bool                       // guarded by writer
	replace            func(string, string) error // seam for faults at the commit boundary
	projectionIOMu     sync.Mutex                 // serializes projection upserts against hard erasure
}

var _ GraphStore = (*JSONGraph)(nil)

type jsonGraphEvidence struct {
	ObjectKind string `json:"object_kind"`
	RevisionID string `json:"revision_id"`
	GraphEvidence
}
type jsonGraphDenial struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

type scopedGraphDenial struct {
	PartitionKey string `json:"partition_key"`
	jsonGraphDenial
}

type jsonGraphSnapshot struct {
	SchemaVersion         int                           `json:"schema_version"`
	Generation            uint64                        `json:"generation"`
	Records               map[string]MemoryRecord       `json:"records"`
	Lineages              map[string]MemoryLineage      `json:"lineages"`
	Links                 map[string]MemoryLink         `json:"links"`
	LinkRevisions         map[string]MemoryLinkRevision `json:"link_revisions"`
	Evidence              []jsonGraphEvidence           `json:"evidence"`
	Entities              map[string]MemoryEntity       `json:"entities"`
	Mentions              map[string]MemoryMention      `json:"mentions"`
	Assignments           map[string]MentionAssignment  `json:"assignments"`
	Decisions             map[string]EntityDecision     `json:"decisions"`
	ScopedDenials         []scopedGraphDenial           `json:"scoped_denials,omitempty"`
	Denials               []jsonGraphDenial             `json:"denials"`
	ForgottenSessions     []string                      `json:"forgotten_sessions"`
	ErasureEdges          []graphErasureEdge            `json:"erasure_edges,omitempty"`
	Work                  []GraphWork                   `json:"work"`
	SyncSignerWork        []syncSignerWork              `json:"sync_signer_work,omitempty"`
	SyncPublications      []syncPublication             `json:"sync_publications,omitempty"`
	SyncObjects           []SyncObject                  `json:"sync_objects"`
	SyncOperations        []syncStoredOperation         `json:"sync_operations"`
	SyncPending           []syncPendingDependency       `json:"sync_pending"`
	SyncEvents            []SyncStoredEvent             `json:"sync_events"`
	SyncOutcomes          []SyncRelayOutcome            `json:"sync_outcomes"`
	SyncDevices           []SyncDevice                  `json:"sync_devices"`
	QuarantinedAssertions []jsonQuarantinedAssertion    `json:"quarantined_assertions"`
	LegacyConflicts       []JSONLegacyConflict          `json:"legacy_conflicts"`
	Migration             GraphMigrationReport          `json:"migration"`

	Candidates map[string]ReflectionCandidate `json:"candidates"`

	// Derived from canonical collections, never serialized.
	recall           jsonRecallIndex
	lineageIDs       []string
	recentLineageIDs []string
	curationSubjects map[curationSubject][]string
	curationRemovals map[[3]string]bool
	aliases          map[string][]EntityAlias
	forgotten        map[string]bool
	denials          map[[2]string]bool
	scopedDenied     map[[3]string]bool
	erasedWork       map[GraphWorkRef]bool
	linkKeys         map[jsonLinkKey]string
	mentionKeys      map[jsonMentionKey]string
	workKeys         map[[2]string]int
	workByRef        map[GraphWorkRef][]int
	signerByRef      map[GraphWorkRef][]int
	sqliteDraft      bool
	revokedWorkRefs  map[GraphWorkRef]bool // Transaction-only SQL deletion set.
}

func newJSONGraphSnapshot() *jsonGraphSnapshot {
	return &jsonGraphSnapshot{
		SchemaVersion: jsonGraphSchemaVersion, Records: map[string]MemoryRecord{}, Lineages: map[string]MemoryLineage{},
		Candidates: map[string]ReflectionCandidate{},
		Links:      map[string]MemoryLink{}, LinkRevisions: map[string]MemoryLinkRevision{}, Evidence: []jsonGraphEvidence{},
		Entities: map[string]MemoryEntity{}, Mentions: map[string]MemoryMention{}, Assignments: map[string]MentionAssignment{},
		Decisions: map[string]EntityDecision{}, Denials: []jsonGraphDenial{}, ForgottenSessions: []string{}, Work: []GraphWork{},
		SyncObjects: []SyncObject{}, SyncOperations: []syncStoredOperation{}, SyncPending: []syncPendingDependency{},
		SyncEvents: []SyncStoredEvent{}, SyncOutcomes: []SyncRelayOutcome{}, SyncDevices: []SyncDevice{},
		QuarantinedAssertions: []jsonQuarantinedAssertion{}, LegacyConflicts: []JSONLegacyConflict{}, Migration: newGraphMigrationReport(),
	}
}

func (s *jsonGraphSnapshot) copy() *jsonGraphSnapshot {
	d := *s
	d.Records = maps.Clone(s.Records)
	d.Candidates = maps.Clone(s.Candidates)
	d.Lineages = maps.Clone(s.Lineages)
	d.Links = maps.Clone(s.Links)
	d.LinkRevisions = maps.Clone(s.LinkRevisions)
	d.Evidence = slices.Clone(s.Evidence)
	d.Entities = maps.Clone(s.Entities)
	d.Mentions = maps.Clone(s.Mentions)
	d.Assignments = maps.Clone(s.Assignments)
	d.Decisions = maps.Clone(s.Decisions)
	d.Denials = slices.Clone(s.Denials)
	d.ScopedDenials = slices.Clone(s.ScopedDenials)
	d.ErasureEdges = slices.Clone(s.ErasureEdges)
	d.Work = slices.Clone(s.Work)
	d.SyncSignerWork = slices.Clone(s.SyncSignerWork)
	d.SyncObjects = slices.Clone(s.SyncObjects)
	d.SyncPublications = slices.Clone(s.SyncPublications)
	d.SyncEvents = slices.Clone(s.SyncEvents)
	d.SyncOperations = slices.Clone(s.SyncOperations)
	d.QuarantinedAssertions = slices.Clone(s.QuarantinedAssertions)
	d.denials = maps.Clone(s.denials)
	d.scopedDenied = maps.Clone(s.scopedDenied)
	d.erasedWork = maps.Clone(s.erasedWork)
	d.linkKeys = maps.Clone(s.linkKeys)
	d.mentionKeys = maps.Clone(s.mentionKeys)
	d.indexWork()
	d.indexSignerWork()
	return &d
}

func DefaultJSONGraphPath() (string, error) {
	if testing.Testing() {
		return "", errors.New("memory: default JSON graph path is disabled under test")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".metiq", "memory-graph.json"), nil
}

// OpenJSONGraph opens the writer, or creates the authority from a complete
// legacy snapshot. An existing envelope is never overwritten by import.
func OpenJSONGraph(ctx context.Context, path string, legacy JSONGraphLegacySources) (*JSONGraph, error) {
	return openJSONGraph(ctx, path, &legacy, false)
}

func openJSONGraph(ctx context.Context, path string, legacy *JSONGraphLegacySources, curationDisabled bool) (*JSONGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var err error
	if path == "" {
		path, err = DefaultJSONGraphPath()
		if err != nil {
			return nil, err
		}
	}
	path, err = canonicalAuthorityPath(path)
	if err != nil {
		return nil, err
	}
	lock, err := lockMemoryAuthority(path)
	if err != nil {
		return nil, err
	}
	g := &JSONGraph{path: path, lock: lock, replace: replaceAuthoritySnapshot, curationDisabled: curationDisabled}
	opened := false
	defer func() {
		if !opened {
			_ = g.Close()
		}
	}()
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if legacy == nil {
			return nil, err
		}
		if err := g.discardPreparedSnapshot(); err != nil {
			return nil, err
		}
		snapshot, err := importJSONGraph(ctx, *legacy)
		if err != nil {
			return nil, err
		}
		if err := g.commit(ctx, snapshot); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		snapshot, err := decodeJSONGraph(raw)
		if err != nil {
			return nil, fmt.Errorf("open JSON memory authority: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := g.discardPreparedSnapshot(); err != nil {
			return nil, err
		}
		g.current.Store(snapshot)
	}
	opened = true
	return g, nil
}

// OpenJSONGraphReadOnly reads an already committed snapshot without locking
// or creating any files. It never opens an uncommitted temporary file.
func OpenJSONGraphReadOnly(ctx context.Context, path string) (*JSONGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if path == "" {
		var err error
		path, err = DefaultJSONGraphPath()
		if err != nil {
			return nil, err
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := decodeJSONGraph(raw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := &JSONGraph{path: path}
	g.current.Store(s)
	return g, nil
}

func (g *JSONGraph) Close() error {
	g.writer.Lock()
	defer g.writer.Unlock()
	g.current.Store(nil)
	if g.lock == nil {
		return nil
	}
	err := g.lock.Close()
	g.lock = nil
	return err
}

type jsonGraphEditorKey struct{}

func (g *JSONGraph) graphEditorSnapshot(ctx context.Context) *jsonGraphSnapshot {
	if s, ok := ctx.Value(jsonGraphEditorKey{}).(*jsonGraphSnapshot); ok {
		return s
	}
	return g.current.Load()
}

func (g *JSONGraph) ReadGraph(ctx context.Context, q GraphQuery, a MemoryAccess) (GraphPage, error) {
	s := g.current.Load()
	if s == nil {
		return GraphPage{}, &GraphUnavailableError{"ReadGraph"}
	}
	return readEditorGraph(context.WithValue(ctx, jsonGraphEditorKey{}, s), g, q, a)
}
func (g *JSONGraph) ListRecords(ctx context.Context, filter GraphRecordFilter, access MemoryAccess) (GraphRecordPage, error) {
	return listAdmittedRecords(ctx, nil, g, filter, access)
}
func (g *JSONGraph) GraphStatus(ctx context.Context) (GraphStatus, error) {
	return g.jsonGraphStatus(ctx)
}

// GetMemoryRecord is the trusted exact-version storage read. As in SQLite,
// authorization belongs to the access gate, not the underlying storage read.
func (g *JSONGraph) GetMemoryRecord(ctx context.Context, id string) (MemoryRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return MemoryRecord{}, false, err
	}
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return MemoryRecord{}, false, os.ErrClosed
	}
	r, ok := s.readRecord(graphID(id))
	l := s.Lineages[r.LineageID]
	if !ok || !s.recordReadable(r) || (l.HeadRecordID == r.ID && l.RetiredAt != nil && r.DeletedAt == nil && r.SupersededBy == "") {
		return MemoryRecord{}, false, nil
	}
	return copyJSONGraphRecord(r)
}

func copyJSONGraphRecord(r MemoryRecord) (MemoryRecord, bool, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return MemoryRecord{}, false, err
	}
	var copy MemoryRecord
	if err := decodeJSONGraphValue(raw, &copy); err != nil {
		return MemoryRecord{}, false, err
	}
	return copy, true, nil
}

func (s *jsonGraphSnapshot) readRecord(id string) (MemoryRecord, bool) {
	r, ok := s.Records[id]
	l := s.Lineages[r.LineageID]
	if l.HeadRecordID == r.ID {
		r.Pinned = l.Pinned
	}
	return r, ok
}

func (g *JSONGraph) ApplyGraphMutation(ctx context.Context, m GraphMutation, actor GraphActor) (GraphReceipt, error) {
	change, queue, err := prepareGraphMutation(ctx, m, &actor)
	if err != nil {
		return GraphReceipt{}, err
	}
	g.writer.Lock()
	defer g.writer.Unlock()
	if err := ctx.Err(); err != nil {
		return GraphReceipt{}, err
	}
	s := g.current.Load()
	if s == nil {
		return GraphReceipt{}, os.ErrClosed
	}
	if fence, guarded := ctx.Value(graphEditGenerationKey{}).(graphEditFence); guarded {
		if s.Generation != fence.generation {
			return GraphReceipt{}, ErrGraphReadChanged
		}
		actor.Now = time.Now().UTC()
		if fence.expired(actor.Now) {
			return GraphReceipt{}, ErrGraphNotFound
		}
	}

	if g.lock == nil {
		return GraphReceipt{}, &GraphUnavailableError{"read-only authority"}
	}
	e := jsonGraphExecutor{ctx: ctx, path: g.path, s: s.copy(), actor: actor}
	if err := e.apply(change, queue); err != nil {
		return GraphReceipt{}, err
	}
	if len(e.receipt.Changed) != 0 {
		return g.commitGraphChanges(ctx, &e)
	}
	return e.receipt, nil
}

// commitGraphChanges commits an executor's private snapshot, including any
// lifecycle changes staged alongside the graph mutation.
func (g *JSONGraph) commitGraphChanges(ctx context.Context, e *jsonGraphExecutor) (GraphReceipt, error) {
	if e.s.Generation == math.MaxUint64 {
		return GraphReceipt{}, errors.New("JSON graph generation exhausted")
	}
	var err error
	var published bool
	if g.syncPublisher != nil {
		published, err = g.syncPublisher.commitWork(ctx, e.s, e.receipt, e.actor, e.syncForget)
		if err != nil {
			return GraphReceipt{}, err
		}
	}
	if err := stageDetachedJSONRevocations(ctx, e.s, g.syncPublisher, e.receipt, e.actor, e.syncForget); err != nil {
		return GraphReceipt{}, err
	}
	e.s.Generation++
	if err := g.commit(ctx, e.s, e.receipt); err != nil {
		var uncertain *JSONGraphDurabilityError
		if errors.As(err, &uncertain) {
			if published && !e.syncForget.localOnly {
				g.writer.afterCommit(g.syncPublisher.wake)
			}
			return e.receipt, err
		}
		return GraphReceipt{}, err
	}
	if published && !e.syncForget.localOnly {
		g.writer.afterCommit(g.syncPublisher.wake)
	}
	return e.receipt, nil
}

// The exclusive authority lock owns this reserved pathname. No uncommitted
// bytes are eligible for recovery; a stale file might contain erased content.
func (g *JSONGraph) preparedPath() string { return g.path + ".mg-commit.tmp" }
func (g *JSONGraph) discardPreparedSnapshot() error {
	if err := os.Remove(g.preparedPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (g *JSONGraph) commit(ctx context.Context, s *jsonGraphSnapshot, receipts ...GraphReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current := g.current.Load()
	durableChanged := g.durableWorkEnabled && current != nil && durableDataChanged(current, s)
	if durableChanged {
		enqueueDurableWork(s, time.Now())
	}
	curationChanged := !g.graphCurationDisabled() && current != nil && enqueueJSONCuration(current, s)
	if g.enrichmentEnabled && current != nil {
		enqueueJSONEnrichment(current, s)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode JSON memory authority: %w", err)
	}
	// Validate the exact bytes that will be reopened, and detach any values
	// shared with the caller before publication.
	checked, err := decodeJSONGraph(raw)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(g.preparedPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, writeErr := f.Write(raw)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var publish func()
	if current != nil && g.graphCommits.enabled() {
		publish = g.graphCommits.stamp(jsonCommitAdmissions(current, checked, receipts))
	}
	if err := g.replace(name, g.path); err != nil {
		return err
	}
	// No rollback or cancellation after rename. Publish even if directory
	// sync fails, and report the durability uncertainty to the writer.
	syncErr := syncAuthorityDirectory(filepath.Dir(g.path))
	g.current.Store(checked)
	g.writer.afterCommit(publish)
	g.projectionWake.Notify()
	if curationChanged {
		g.curationWake.Notify()
	}
	if g.enrichmentEnabled {
		g.enrichmentWake.Notify()
	}
	if durableChanged {
		g.markdownWake.Notify()
	}
	if syncErr != nil {
		return &JSONGraphDurabilityError{syncErr}
	}
	return nil
}

func decodeJSONGraphValue(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON graph data")
	}
	return nil
}

func (g *JSONGraph) graphVisibleLinkRevision(ctx context.Context, id string) (MemoryLinkRevision, error) {
	if err := ctx.Err(); err != nil {
		return MemoryLinkRevision{}, err
	}
	s := g.current.Load()
	if s == nil {
		return MemoryLinkRevision{}, os.ErrClosed
	}
	v, ok := s.LinkRevisions[id]
	l := s.Links[v.LinkID]
	if !ok || s.denials[[2]string{"assertion", l.LinkID}] || s.Lineages[l.SrcLineageID].RetiredAt != nil || s.Lineages[l.DstLineageID].RetiredAt != nil {
		return MemoryLinkRevision{}, ErrGraphNotFound
	}
	for _, e := range s.Evidence {
		if e.ObjectKind != "link" || s.LinkRevisions[e.RevisionID].LinkID != l.LinkID {
			continue
		}
		r, ok := s.Records[e.RecordID]
		if !ok || !s.recordReadable(r) || r.DeletedAt != nil || s.Lineages[r.LineageID].RetiredAt != nil {
			return MemoryLinkRevision{}, ErrGraphNotFound
		}
	}
	v.Provenance.Evidence = slices.Clone(v.Provenance.Evidence)
	return v, nil
}

func (g *JSONGraph) graphAliases(ctx context.Context, id string) ([]EntityAlias, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	return slices.Clone(s.aliases[graphID(id)]), nil
}

func (g *JSONGraph) graphDueWork(ctx context.Context, kind GraphWorkKind, now time.Time, limit int) ([]GraphWork, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, invalidGraph("work read requires a positive limit")
	}
	s := g.current.Load()
	if s == nil {
		return nil, os.ErrClosed
	}
	var out []GraphWork
	for _, w := range s.Work {
		if w.Kind == kind && !w.DueAt.After(now) {
			w.Payload = slices.Clone(w.Payload)
			out = append(out, w)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DueAt.Equal(out[j].DueAt) {
			return out[i].Key < out[j].Key
		}
		return out[i].DueAt.Before(out[j].DueAt)
	})
	return out[:min(limit, len(out))], nil
}

func (g *JSONGraph) MapSyncObject(ctx context.Context, q SyncObjectRequest) (SyncObject, error) {
	if !q.valid() {
		return SyncObject{}, errors.New("invalid memory object mapping")
	}
	g.writer.Lock()
	defer g.writer.Unlock()
	if err := ctx.Err(); err != nil {
		return SyncObject{}, err
	}
	s := g.current.Load()
	if s == nil {
		return SyncObject{}, os.ErrClosed
	}
	if q.ObjectID != "" && s.denials[[2]string{"replica_object", syncLocalID(q.Space.key(), "deny", q.ObjectID)}] {
		return SyncObject{}, ErrSyncIneligible
	}
	i := findSyncObject(q, s.SyncObjects)
	var m SyncObject
	if i >= 0 {
		m = s.SyncObjects[i]
	}
	next, err := q.resolve(m)
	if err != nil {
		return SyncObject{}, err
	}
	if m == next {
		return m, nil
	}
	if g.lock == nil {
		return SyncObject{}, &GraphUnavailableError{"read-only authority"}
	}
	if s.Generation == math.MaxUint64 {
		return SyncObject{}, errors.New("JSON graph generation exhausted")
	}
	draft := s.copy()
	if i >= 0 {
		draft.SyncObjects[i] = next
	} else {
		draft.SyncObjects = append(draft.SyncObjects, next)
	}
	draft.Generation++
	if err := g.commit(ctx, draft); err != nil {
		return SyncObject{}, err
	}
	return next, nil
}

func (g *JSONGraph) lookupSyncObject(ctx context.Context, q SyncObjectRequest) (SyncObject, bool, error) {
	if err := ctx.Err(); err != nil {
		return SyncObject{}, false, err
	}
	s := g.current.Load()
	if s == nil {
		return SyncObject{}, false, os.ErrClosed
	}
	i := findSyncObject(q, s.SyncObjects)
	if i < 0 {
		return SyncObject{}, false, nil
	}
	return s.SyncObjects[i], true, nil
}

func (g *JSONGraph) lookupSyncPublication(ctx context.Context, space, id string) (syncPublication, bool, error) {
	if err := ctx.Err(); err != nil {
		return syncPublication{}, false, err
	}
	s := g.current.Load()
	if s == nil {
		return syncPublication{}, false, os.ErrClosed
	}
	for _, p := range s.SyncPublications {
		if p.Space == space && p.OperationID == id {
			// Event tags are slices: never lend out the authoritative snapshot.
			p.Event.Tags = copySyncTags(p.Event.Tags)
			return p, true, nil
		}
	}
	return syncPublication{}, false, nil
}

func (g *JSONGraph) rememberSyncPublication(ctx context.Context, p syncPublication) (syncPublication, error) {
	g.writer.Lock()
	defer g.writer.Unlock()
	old, ok, err := g.lookupSyncPublication(ctx, p.Space, p.OperationID)
	if err != nil {
		return syncPublication{}, err
	}
	if ok {
		if old.Digest != p.Digest {
			return syncPublication{}, errors.New("conflicting immutable memory operation")
		}
		return old, nil
	}
	s := g.current.Load()
	if g.lock == nil {
		return syncPublication{}, &GraphUnavailableError{"read-only authority"}
	}
	if s.Generation == math.MaxUint64 {
		return syncPublication{}, errors.New("JSON graph generation exhausted")
	}
	draft := s.copy()
	p.Event.Tags = copySyncTags(p.Event.Tags)
	draft.SyncPublications = append(draft.SyncPublications, p)
	draft.Generation++
	if err := g.commit(ctx, draft); err != nil {
		return syncPublication{}, err
	}
	p, _, err = g.lookupSyncPublication(ctx, p.Space, p.OperationID)
	return p, err
}
