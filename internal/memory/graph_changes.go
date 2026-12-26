package memory

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"
)

// GraphCommit contains only the authorization facts needed by the consumer.
// Witnesses from either side of a change are independent; requirements within
// a witness (for example the endpoints and evidence of a link) are conjunctive.
type GraphCommit struct {
	At        time.Time
	witnesses []graphAdmission
}

type graphAdmission struct {
	records     []MemoryRecord
	history     bool
	proposed    bool
	from, until *time.Time
}

func (c GraphCommit) Allows(ctx context.Context, access MemoryAccess, current func(session string) bool) bool {
	for _, w := range c.witnesses {
		if w.proposed && (access.binding == nil || !access.binding.Admin) ||
			w.from != nil && w.from.After(c.At) || w.until != nil && !c.At.Before(*w.until) {
			continue
		}
		if len(w.records) != 0 && !slices.ContainsFunc(w.records, func(r MemoryRecord) bool {
			return !access.ForHistory(w.history).allowsAt(ctx, r, c.At)
		}) && (current == nil || !slices.ContainsFunc(w.records, func(r MemoryRecord) bool { return !current(r.Source.SessionID) })) {
			return true
		}
	}
	return false
}

func admissionFacts(r MemoryRecord) *MemoryRecord {
	var keywords []string
	for _, k := range r.Keywords {
		if len(k) >= len(memoryScopeAgentKeyword) && k[:len(memoryScopeAgentKeyword)] == memoryScopeAgentKeyword {
			keywords = append(keywords, k)
		}
	}
	return &MemoryRecord{ID: r.ID, LineageID: r.LineageID, AgentID: r.AgentID, Scope: r.Scope,
		PartitionKey: r.PartitionKey, Keywords: keywords, Source: MemorySource{SessionID: r.Source.SessionID},
		ValidFrom: r.ValidFrom, ValidUntil: r.ValidUntil, DeletedAt: r.DeletedAt, SupersededBy: r.SupersededBy}
}

// graphWriterLock queues successful commit hooks on the current writer.
// Detach them before unlocking so a subsequent writer owns a fresh queue.
// Hooks run with neither the transaction nor this writer lock held.
type graphWriterLock struct {
	sync.RWMutex
	after []func()
}

func (m *graphWriterLock) afterCommit(publish func()) {
	if publish != nil {
		m.after = append(m.after, publish)
	}
}

func (m *graphWriterLock) Unlock() {
	after := m.after
	m.after = nil
	m.RWMutex.Unlock()
	for _, publish := range after {
		publish()
	}
}

type graphCommitSink struct {
	mu      sync.Mutex
	prepare func() func(GraphCommit)
}

func (s *graphCommitSink) set(prepare func() func(GraphCommit)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepare = prepare
}

func (s *graphCommitSink) enabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepare != nil
}

// stamp obtains the policy fence before the durable boundary, not when the
// hook runs after writer unlock. A failed transaction discards the hook.
func (s *graphCommitSink) stamp(w []graphAdmission) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(w) == 0 || s.prepare == nil {
		return nil
	}
	send := s.prepare()
	commit := GraphCommit{At: time.Now(), witnesses: w}
	return func() { send(commit) }
}

// ObserveGraphCommits attaches a two-phase mailbox sink. prepare takes an
// admission fence before the durable commit; its return value enqueues only
// on success, after writer unlock. prepare must not reenter the authority;
// the returned hook only hands the receipt off, never delivers to subscribers.
func ObserveGraphCommits(store Store, prepare func() func(GraphCommit)) func() {
	var sink *graphCommitSink
	switch a := graphAuthority(store).(type) {
	case *SQLiteBackend:
		sink = &a.graphCommits
	case *JSONGraph:
		sink = &a.graphCommits
	default:
		return func() {}
	}
	sink.set(prepare)
	return func() { sink.set(nil) }
}

type admissionLookup func(id string, lineage bool) (MemoryRecord, bool)

func captureAdmission(dst []graphAdmission, kind string, v *GraphVisibility, lookup admissionLookup) []graphAdmission {
	if v == nil {
		return dst
	}
	var a graphAdmission
	switch kind {
	case "record", "lineage":
		if v.record != nil {
			a.records = []MemoryRecord{*v.record}
			a.history = kind == "record" // Exact version reads may opt into history.
		}
	case "entity":
		if len(v.RecordIDs) == 0 {
			return dst
		}
		for _, id := range v.RecordIDs {
			r, ok := lookup(id, false)
			if !ok || r.PartitionKey != v.PartitionKey {
				return dst
			}
			a.records = append(a.records, *admissionFacts(r))
		}

	case "link":
		if (v.State != LinkActive && v.State != LinkProposed) || len(v.LineageIDs) != 2 {
			return dst
		}
		a.proposed, a.from, a.until = v.State == LinkProposed, v.validFrom, v.validUntil
		for _, id := range v.LineageIDs {
			r, ok := lookup(id, true)
			if !ok || r.PartitionKey != v.PartitionKey {
				return dst
			}
			a.records = append(a.records, *admissionFacts(r))
		}
		for _, id := range v.RecordIDs {
			r, ok := lookup(id, false)
			if !ok || r.PartitionKey != v.PartitionKey {
				return dst
			}
			a.records = append(a.records, *admissionFacts(r))
		}
	}
	if len(a.records) > 0 {
		return append(dst, a)
	}
	return dst
}

func (s *jsonGraphSnapshot) admissionLookup(id string, lineage bool) (MemoryRecord, bool) {
	if lineage {
		id = s.Lineages[id].HeadRecordID
	}
	r, ok := s.readRecord(id)
	l := s.Lineages[r.LineageID]
	return r, ok && l.HeadRecordID == r.ID && l.RetiredAt == nil && s.recordReadable(r)
}

func jsonCommitAdmissions(before, after *jsonGraphSnapshot, receipts []GraphReceipt) (w []graphAdmission) {
	if len(receipts) != 0 {
		for _, receipt := range receipts {
			for _, c := range receipt.Changed {
				w = captureAdmission(w, c.Kind, c.Before, before.admissionLookup)
				w = captureAdmission(w, c.Kind, c.After, after.admissionLookup)
			}
		}
		return w
	}
	// Bulk maintenance and restore publish at the same snapshot commit point.
	// Compare only graph content and admission, not queue or sync metadata.
	for _, pair := range [][2]*jsonGraphSnapshot{{before, after}, {after, before}} {
		here, other := pair[0], pair[1]
		for id, r := range here.Records {
			if !here.recordReadable(r) {
				continue
			}
			if old, ok := other.Records[id]; ok && other.recordReadable(old) &&
				reflect.DeepEqual(r, old) && reflect.DeepEqual(here.Lineages[r.LineageID], other.Lineages[r.LineageID]) {
				continue
			}
			if _, current := here.admissionLookup(id, false); current || r.SupersededBy != "" {
				w = captureAdmission(w, "record", recordGraphVisibility(r), here.admissionLookup)
			}
		}
		for id, l := range here.Links {
			if old, ok := other.Links[id]; ok && old.HeadRevisionID == l.HeadRevisionID {
				continue
			}
			rev := here.LinkRevisions[l.HeadRevisionID]
			executor := jsonGraphExecutor{}
			w = captureAdmission(w, "link", executor.linkVisibility(l, rev), here.admissionLookup)
		}
		for id, mention := range here.Mentions {
			if here.Assignments[mention.HeadAssignmentID].EntityID == "" {
				continue
			}
			if prev, ok := other.Mentions[id]; ok && reflect.DeepEqual(prev, mention) {
				continue
			}
			assignment := here.Assignments[mention.HeadAssignmentID]
			entity := here.Entities[assignment.EntityID]
			w = captureAdmission(w, "entity", entityAdmissionVisibility(entity.PartitionKey, mention, assignment, entity.Provenance), here.admissionLookup)
		}

	}
	return w
}

// A changed alias/assignment can witness entity visibility only through its
// own support, not an unrelated mention of the same entity. Match graph
// admission's conjunctive mention, assignment and entity provenance checks.
func entityAdmissionVisibility(partition string, mention MemoryMention, assignment MentionAssignment, entity GraphProvenance) *GraphVisibility {
	v := &GraphVisibility{PartitionKey: partition, RecordIDs: []string{mention.RecordID}}
	for _, p := range []GraphProvenance{mention.Provenance, assignment.Provenance, entity} {
		for _, ev := range p.Evidence {
			if !slices.Contains(v.RecordIDs, ev.RecordID) {
				v.RecordIDs = append(v.RecordIDs, ev.RecordID)
			}
		}
	}
	return v
}
