package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"metiq/internal/config"
)

// AccessBinding is resolved at the daemon boundary, never from request fields.
type AccessBinding struct {
	standalone         bool
	graphPartitions    *graphPartitionMemo
	TeamOperatorPubKey string // Verified Nostr identity, not a device/proxy subject.
	PartitionBinding
	Agents                                        []string
	Teams                                         config.MemoryTeams
	Operator, Admin, Prompt, History, AllowLegacy bool
	Available                                     func() bool
	SessionAgent                                  func(string) string
	SessionAllows                                 func(context.Context, string) bool
	// WithSessionWrites must hold session admission across the supplied commit.
	// The callback does not call back into session coordination.
	WithSessionWrites func(context.Context, []string, func() error) error
}

func NewMemoryAccess(binding AccessBinding) MemoryAccess { return MemoryAccess{binding: &binding} }

// NewStandaloneMemoryAccess is for the local CLI, which already has filesystem
// access to the authority. Never use it for gateway or agent requests.
func NewStandaloneMemoryAccess(agentID string, agents []string) MemoryAccess {
	return NewMemoryAccess(AccessBinding{standalone: true, Operator: true, Admin: true,
		PartitionBinding: PartitionBinding{AgentID: agentID}, Agents: agents})
}

type memoryAccessKey struct{}

func WithMemoryAccess(ctx context.Context, access MemoryAccess) context.Context {
	return context.WithValue(ctx, memoryAccessKey{}, access)
}

func MemoryAccessFromContext(ctx context.Context) (MemoryAccess, bool) {
	a, ok := ctx.Value(memoryAccessKey{}).(MemoryAccess)
	return a, ok
}

func (a MemoryAccess) ForPrompt() MemoryAccess {
	if a.binding == nil {
		return a
	}
	b := *a.binding
	b.Prompt, b.History = true, false
	return NewMemoryAccess(b)
}

func (a MemoryAccess) ForHistory(history bool) MemoryAccess {
	if a.binding == nil {
		return a
	}
	b := *a.binding
	b.History = history && !b.Prompt
	return NewMemoryAccess(b)
}

func recordLifecycleAllows(r MemoryRecord, now time.Time, history bool) bool {
	return r.ID != "" && r.DeletedAt == nil && r.PartitionKey != QuarantinePartitionKey && !r.ValidFrom.After(now) &&
		(history || (r.SupersededBy == "" && (r.ValidUntil == nil || now.Before(*r.ValidUntil))))
}

// ResolveRecordAgent reconciles exact attribution with a trusted source session.
// A legacy keyword is a case-insensitive selector, never an exact identity.
func ResolveRecordAgent(r MemoryRecord, agents []string, sessionAgent string) (string, bool) {
	if r.AgentID != "" {
		return r.AgentID, sessionAgent == "" || sessionAgent == r.AgentID
	}
	tag, valid := RecordAgent(r)
	if !valid {
		return "", false
	}
	if tag == "" {
		return sessionAgent, true
	}
	var match string
	for _, id := range agents {
		if strings.EqualFold(tag, id) {
			if match != "" && match != id {
				return "", false
			}
			match = id
		}
	}
	return match, match != "" && (sessionAgent == "" || sessionAgent == match)
}

// Allows checks one hydrated version. Callers must also verify the authority
// head and forget fences before delivery.
func (a MemoryAccess) Allows(ctx context.Context, r MemoryRecord) bool {
	return a.allowsAt(ctx, r, time.Now())
}

func (a MemoryAccess) allowsAt(ctx context.Context, r MemoryRecord, now time.Time) bool {
	return a.binding != nil && recordLifecycleAllows(r, now, a.binding.History) && a.allowsBinding(ctx, r)
}

func (a MemoryAccess) allowsBinding(ctx context.Context, r MemoryRecord) bool {
	b := a.binding
	if b == nil || ctx.Err() != nil || (b.Available != nil && !b.Available()) {
		return false
	}
	if b.standalone {
		if r.PartitionKey == "" || r.LineageID == "" {
			return false
		}
		if b.AgentID == "" {
			return true
		}
		attributed, ok := ResolveRecordAgent(r, b.Agents, "")
		return ok && attributed == b.AgentID
	}
	if b.AgentID == "" {
		return false
	}
	session := r.Source.SessionID
	var sessionAgent string
	if session != "" && b.SessionAgent != nil {
		sessionAgent = b.SessionAgent(session)
	}
	attributed, valid := ResolveRecordAgent(r, b.Agents, sessionAgent)
	if !valid {
		return false
	}
	if attributed == "" && r.Scope == MemoryRecordScopeAgent {
		if parts := partitionParts(r.PartitionKey); len(parts) == 3 {
			attributed = parts[2]
		}
	}
	if r.PartitionKey == "" {
		if !b.AllowLegacy || r.LineageID != "" || r.Scope == MemoryRecordScopeTeam {
			return false
		}
		if !b.Operator && (session == "" || session != b.SessionID) {
			return false
		}
		if attributed == "" && b.Operator {
			attributed = "main"
		}
	} else {
		p := b.PartitionBinding
		switch r.Scope {
		case MemoryRecordScopeTeam:
			var agent, operator string
			if b.Operator {
				operator = b.TeamOperatorPubKey
			} else {
				agent = p.AgentID
			}
			key, err := TeamPartitionKey(b.Teams, RecordTeamID(r), agent, operator)
			if err != nil || key != r.PartitionKey {
				return false
			}
		case MemoryRecordScopeUser, MemoryRecordScopeAgent, MemoryRecordScopeProject:
			if !b.matchesOwnedPartition(r.Scope, r.PartitionKey) {
				return false
			}
		case MemoryRecordScopeSession, MemoryRecordScopeLocal:
			if b.Operator {
				p.SessionID = session
			}
			key, err := p.Key(r.Scope)
			if err != nil || key != r.PartitionKey {
				return false
			}
		default:
			return false
		}
	}
	if attributed == "" && (r.Scope == MemoryRecordScopeLocal || r.Scope == MemoryRecordScopeSession) && !b.Operator && session == b.SessionID {
		attributed = b.AgentID
	}
	if attributed != b.AgentID && (b.Operator || r.Scope != MemoryRecordScopeTeam) {
		return false
	}
	if session != "" && b.SessionAllows != nil && !b.SessionAllows(ctx, session) {
		return false
	}
	if session != "" && b.Operator && !b.Admin && b.SessionAllows == nil {
		return false
	}
	return !b.Prompt || IsMemoryInjectionEligible(indexedMemoryFromDoc(r.ToDoc()))
}

type graphPartitionMemo struct {
	mu      sync.Mutex
	matches map[[2]string]bool
}

// Only memoize the pure canonical partition comparison for this access binding.
// Availability, source attribution, session membership and all other admission
// checks still run against live policy on each check, including revalidation.
func (a MemoryAccess) withGraphPartitionMemo() MemoryAccess {
	if a.binding == nil {
		return a
	}
	b := *a.binding
	b.graphPartitions = &graphPartitionMemo{matches: make(map[[2]string]bool)}
	return NewMemoryAccess(b)
}

func (b *AccessBinding) matchesOwnedPartition(scope, stored string) (matches bool) {
	if memo := b.graphPartitions; memo != nil {
		k := [2]string{scope, stored}
		memo.mu.Lock()
		defer memo.mu.Unlock()
		if got, found := memo.matches[k]; found {
			return got
		}
		// A graph scan can cover a store-wide view. Do not retain an unbounded
		// map when every record belongs to a different partition.
		if len(memo.matches) < editorNodes {
			defer func() { memo.matches[k] = matches }()
		}
	}
	p := b.PartitionBinding
	if b.Operator && b.Admin {
		parts := partitionParts(stored)
		if len(parts) < 2 {
			return false
		}
		p.OwnerPubKey = parts[1]
		if scope == MemoryRecordScopeProject && len(parts) == 3 {
			p.WorkspaceID = parts[2]
		}
	}
	key, err := p.Key(scope)
	return err == nil && key == stored
}

// admittedProducerSource is the record gate for an autonomous writer working
// within one stored partition, not a grant of access to a caller. Store writers
// must additionally check the current head and forget fences.
func admittedProducerSource(actor GraphActor, r MemoryRecord) bool {
	if r.PartitionKey != actor.PartitionKey || r.AgentID != actor.AgentID || !recordLifecycleAllows(r, actor.Now, false) {
		return false
	}
	parts := partitionParts(actor.PartitionKey)
	if len(parts) < 2 || parts[0] != r.Scope {
		return false
	}
	switch r.Scope {
	case MemoryRecordScopeSession, MemoryRecordScopeLocal:
		return len(parts) == 2 && r.Source.SessionID != "" && r.Source.SessionID == parts[1] && r.Source.SessionID == actor.SessionID
	case MemoryRecordScopeAgent:
		return len(parts) == 3 && r.AgentID == parts[2]
	case MemoryRecordScopeProject:
		return len(parts) == 3
	case MemoryRecordScopeUser, MemoryRecordScopeTeam:
		return len(parts) == 2
	default:
		return false
	}
}

func partitionParts(key string) []string {
	var parts []string
	raw, ok := strings.CutPrefix(key, "mg1:")
	if !ok || json.Unmarshal([]byte(raw), &parts) != nil {
		return nil
	}
	return parts
}

// ReadAdmittedMemory rehydrates after external admission so a record retired
// or forgotten during a session check is not delivered.
func ReadAdmittedMemory(ctx context.Context, store Store, access MemoryAccess, id string) (MemoryRecord, bool, error) {
	return readAdmittedMemory(ctx, access, id,
		func(ctx context.Context, id string) (MemoryRecord, bool, error) {
			return GetMemoryRecord(ctx, store, id)
		},
		MemoryEditorAuthority(store),
		func(r MemoryRecord) bool { return MemoryEditorBlocked(store, r) },
	)
}

type recordAccessRead func(context.Context, string) (MemoryRecord, bool, error)

func readAdmittedMemory(ctx context.Context, access MemoryAccess, id string, get recordAccessRead, editor MemoryEditorStore, blocked func(MemoryRecord) bool) (MemoryRecord, bool, error) {
	r, found, err := get(ctx, id)
	if err != nil || !found || blocked(r) || !access.Allows(ctx, r) {
		return MemoryRecord{}, false, err
	}
	reload := func(r MemoryRecord) (MemoryRecord, bool, error) {
		if r.LineageID != "" && !access.binding.History {
			if editor == nil {
				return MemoryRecord{}, false, nil
			}
			head, ok, err := editor.MemoryEditorHead(ctx, r.LineageID)
			return head, ok && head.ID == id && !blocked(head), err
		}
		exact, ok, err := get(ctx, id)
		return exact, ok && !blocked(exact), err
	}
	r, found, err = reload(r)
	if err != nil || !found || !access.Allows(ctx, r) {
		return MemoryRecord{}, false, err
	}
	// The last external callback can itself overlap a concurrent retirement
	// or forget. Close that window with a storage check, not another callback.
	fresh, found, err := reload(r)
	if err != nil || !found || !recordLifecycleAllows(fresh, time.Now(), access.binding.History) || !sameMemoryAdmission(fresh, r) {
		return MemoryRecord{}, false, err
	}
	return fresh, true, ctx.Err()
}

// sameMemoryAdmission compares the body and admission inputs after the last
// external authorization callback. The caller separately checks lifecycle.
func sameMemoryAdmission(fresh, r MemoryRecord) bool {
	return fresh.ID == r.ID && fresh.Text == r.Text && fresh.AgentID == r.AgentID && fresh.Scope == r.Scope &&
		fresh.PartitionKey == r.PartitionKey && fresh.Source == r.Source && fresh.OriginClass == r.OriginClass &&
		fresh.SessionKind == r.SessionKind && fresh.Taint == r.Taint && fresh.RecalledContent == r.RecalledContent &&
		slices.Equal(fresh.Keywords, r.Keywords)
}

// AdmitMemoryHits preserves ranking order but uses the authority's body and
// metadata. The projection is a source of candidate IDs only.
func AdmitMemoryHits(ctx context.Context, store Store, access MemoryAccess, hits []IndexedMemory) ([]IndexedMemory, error) {
	out := make([]IndexedMemory, 0, len(hits))
	for _, hit := range hits {
		r, ok, err := ReadAdmittedMemory(ctx, store, access, hit.MemoryID)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, indexedMemoryFromDoc(r.ToDoc()))
		}
	}
	return out, ctx.Err()
}

// ReadAdmittedHead resolves the current version at the lineage position and
// rechecks it after authorization, without holding storage across callbacks.
func ReadAdmittedHead(ctx context.Context, store Store, access MemoryAccess, lineage string) (MemoryRecord, bool, error) {
	editor := MemoryEditorAuthority(store)
	if editor == nil {
		return MemoryRecord{}, false, &GraphUnavailableError{Operation: "ReadAdmittedHead"}
	}
	return readAdmittedHead(ctx, store, editor, access.ForHistory(false), lineage)
}

func readAdmittedHead(ctx context.Context, store Store, editor MemoryEditorStore, access MemoryAccess, lineage string) (MemoryRecord, bool, error) {
	r, ok, err := editor.MemoryEditorHead(ctx, lineage)
	if err != nil || !ok {
		return MemoryRecord{}, false, err
	}
	return readAdmittedMemory(ctx, access, r.ID, func(context.Context, string) (MemoryRecord, bool, error) {
		return r, true, nil
	}, editor, func(r MemoryRecord) bool { return MemoryEditorBlocked(store, r) })
}

// ReadAdmittedHeads resolves current heads in bounded batches. Each admission
// pass closes the storage read before calling external authorization, and the
// final reload checks for changes made during those callbacks. Missing and
// hidden lineages are both absent from the result.
func ReadAdmittedHeads(ctx context.Context, store Store, access MemoryAccess, lineages []string) (map[string]MemoryRecord, error) {
	reader, ok := MemoryEditorAuthority(store).(memoryEditorBatchReader)
	if !ok {
		return nil, &GraphUnavailableError{Operation: "ReadAdmittedHeads"}
	}
	access = access.ForHistory(false)
	out := make(map[string]MemoryRecord, len(lineages))
	for batch := range slices.Chunk(lineages, memoryEditorBatch) {
		ids := batch
		var admitted map[string]MemoryRecord
		for pass := range 3 {
			if len(ids) == 0 {
				break
			}
			rows, err := reader.memoryEditorHeadBatch(ctx, ids)
			if err != nil {
				return nil, err
			}
			byID := make(map[string]MemoryRecord, len(rows))
			for _, row := range rows {
				byID[row.LineageID] = row
			}
			if pass < 2 {
				next := make([]string, 0, len(rows))
				for _, id := range ids {
					r, ok := byID[id]
					if !ok || (pass == 1 && r.ID != admitted[id].ID) || MemoryEditorBlocked(store, r) || !access.Allows(ctx, r) {
						delete(byID, id)
						continue
					}
					next = append(next, id)
				}
				ids, admitted = next, byID
				continue
			}
			for _, r := range rows {
				if sameMemoryAdmission(r, admitted[r.LineageID]) && recordLifecycleAllows(r, time.Now(), false) && !MemoryEditorBlocked(store, r) {
					out[r.LineageID] = r
				}
			}
		}
	}
	return out, ctx.Err()
}

// ListAdmittedRecords reads bounded storage pages. A continuation is emitted
// only when another visible record exists.
func ListAdmittedRecords(ctx context.Context, store Store, filter GraphRecordFilter, access MemoryAccess) (GraphRecordPage, error) {
	if g, ok := store.(interface {
		ListRecords(context.Context, GraphRecordFilter, MemoryAccess) (GraphRecordPage, error)
	}); ok {
		return g.ListRecords(ctx, filter, access)
	}
	return listAdmittedRecords(ctx, store, MemoryEditorAuthority(store), filter, access)
}

func listAdmittedRecords(ctx context.Context, store Store, editor MemoryEditorStore, filter GraphRecordFilter, access MemoryAccess) (GraphRecordPage, error) {
	p := GraphRecordPage{Records: []MemoryRecord{}}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	err := visitMemoryHeads(ctx, store, editor, filter, access, func(r MemoryRecord) bool {
		if len(p.Records) == limit {
			p.NextCursor = p.Records[len(p.Records)-1].LineageID
			return false
		}
		p.Records = append(p.Records, r)
		return true
	})
	if err != nil {
		return GraphRecordPage{}, err
	}
	return p, nil
}

func matchesGraphRecordFilter(r MemoryRecord, filter GraphRecordFilter) bool {
	return matchesFilter(r.Scope, filter.Scopes) && matchesFilter(r.Type, filter.Types) &&
		!slices.ContainsFunc(filter.Tags, func(tag string) bool { return !slices.Contains(r.Tags, tag) })
}

func visitMemoryHeads(ctx context.Context, store Store, editor MemoryEditorStore, filter GraphRecordFilter, access MemoryAccess, visit func(MemoryRecord) bool) error {
	access = access.ForHistory(false)
	if editor == nil {
		return &GraphUnavailableError{Operation: "ListRecords"}
	}
	if access.binding == nil || (access.binding.Available != nil && !access.binding.Available()) {
		return ctx.Err()
	}
	const batch = 128
	filter.Limit = batch
	for {
		rs, err := editor.MemoryEditorPage(ctx, filter)
		if err != nil {
			return err
		}
		for _, candidate := range rs {
			filter.AfterLineageID = candidate.LineageID
			r, ok, err := readAdmittedHead(ctx, store, editor, access, candidate.LineageID)
			if err != nil {
				return err
			}
			if ok && matchesGraphRecordFilter(r, filter) && !visit(r) {
				return ctx.Err()
			}
		}
		if len(rs) < batch {
			return ctx.Err()
		}
	}
}

// LegacyPromptHits is used only by trusted standalone v1 assembly, where
// the old scope tags are the only available partition information.
func LegacyPromptHits(scope ScopedContext, hits []IndexedMemory) []IndexedMemory {
	return FilterMemoryInjectionEligible(FilterByScope(hits, scope))
}

func admittedRankInputs(ctx context.Context, store Store, access MemoryAccess, records []MemoryRecord, ranks []float64) ([]MemoryRecord, []float64, error) {
	visible := records[:0]
	weights := ranks[:0]
	for i, r := range records {
		fresh, ok, err := ReadAdmittedMemory(ctx, store, access, r.ID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			visible = append(visible, fresh)
			weights = append(weights, ranks[i])
		}
	}
	return visible, weights, nil
}

// RedactMemoryRecord removes authority and provenance internals from agent
// results. In particular, references to evidence are not access grants.
func RedactMemoryRecord(r MemoryRecord) MemoryRecord {
	r.PartitionKey, r.Source.FilePath, r.Source.SessionID, r.Source.Ref, r.Source.EventID, r.Source.NostrEventID = "", "", "", "", "", ""
	r.Metadata, r.Supersedes = nil, nil
	r.SupersededBy = ""
	r.Keywords = slices.DeleteFunc(slices.Clone(r.Keywords), func(s string) bool {
		return strings.HasPrefix(s, memoryScopeWorkspaceKeyword)
	})
	return r
}

// AdmittedMemoryDiagnostics reports only the authorized active-head domain.
// Global maintenance details, filesystem locations, and issue samples are
// deliberately an operator surface.
func AdmittedMemoryDiagnostics(ctx context.Context, store Store, access MemoryAccess) (MemoryStatsReport, MemoryHealthReport, error) {
	backend, _ := MemoryAuthorityReadiness(store)
	stats := MemoryStatsReport{Backend: backend, ByType: map[string]int{}, ByScope: map[string]int{}}
	health := MemoryHealthReport{Status: "scoped", Backend: backend, CheckedAt: time.Now().UTC().Format(time.RFC3339), IssueCounts: map[string]int{}}
	sessions := make(map[string]struct{})
	duplicates := make(map[[2]string]int)
	filter := GraphRecordFilter{Limit: 200}
	for {
		page, err := ListAdmittedRecords(ctx, store, filter, access.ForHistory(false))
		if err != nil {
			return stats, health, err
		}
		for _, r := range page.Records {
			stats.TotalRecords++
			stats.ActiveRecords++
			stats.ByType[r.Type]++
			stats.ByScope[r.Scope]++
			if r.Source.SessionID != "" {
				sessions[r.Source.SessionID] = struct{}{}
			}
			if r.Pinned {
				stats.Pinned++
			} else {
				duplicates[[2]string{r.PartitionKey, contentHash(r.Text)}]++
			}
			if isDurableMemory(r) {
				stats.Durable++
			}
		}
		if page.NextCursor == "" {
			break
		}
		filter.AfterLineageID = page.NextCursor
	}
	stats.Sessions = len(sessions)
	health.RecordCount = stats.TotalRecords
	for _, n := range duplicates {
		if n > 1 {
			health.IssueCounts["duplicate_hash"]++
		}
	}
	health.HealthScore = memoryHealthScore(health.RecordCount, health.IssueCounts["duplicate_hash"], len(health.IssueCounts))
	return stats, health, ctx.Err()
}

// AdmitAgentMemoryWrite binds a model-originated write to daemon state and
// checks each evidence target before the mutation acquires any store lock.
func AdmitAgentMemoryWrite(ctx context.Context, store Store, access MemoryAccess, scope string, targets []string) (context.Context, error) {
	b := access.binding
	if b == nil || b.Operator || (b.Available != nil && !b.Available()) || ctx.Err() != nil {
		return ctx, ErrGraphForbidden
	}
	if b.SessionID != "" && b.SessionAllows != nil && !b.SessionAllows(ctx, b.SessionID) {
		return ctx, ErrGraphForbidden
	}
	key, err := b.PartitionBinding.Key(scope)
	if err != nil {
		return ctx, ErrGraphForbidden
	}
	if (scope == MemoryRecordScopeSession || scope == MemoryRecordScopeLocal) && b.SessionID == "" {
		return ctx, ErrGraphForbidden
	}
	for _, id := range targets {
		r, ok, err := ReadAdmittedMemory(ctx, store, access, id)
		if err != nil {
			return ctx, err
		}
		if !ok || r.PartitionKey != key {
			return ctx, ErrGraphNotFound
		}
	}
	return WithMemoryWriteActor(ctx, GraphActor{ID: "agent:" + b.AgentID, AgentID: b.AgentID, SessionID: b.SessionID, PartitionKey: key}), nil
}

func AdmitAgentMemoryTarget(ctx context.Context, store Store, access MemoryAccess, id string) (context.Context, MemoryRecord, error) {
	r, ok, err := ReadAdmittedMemory(ctx, store, access, id)
	if err != nil {
		return ctx, MemoryRecord{}, err
	}
	if !ok || r.PartitionKey == "" || access.binding.Operator {
		return ctx, MemoryRecord{}, ErrGraphNotFound
	}
	b := access.binding
	return WithMemoryWriteActor(ctx, GraphActor{ID: "agent:" + b.AgentID, AgentID: b.AgentID, SessionID: r.Source.SessionID, PartitionKey: r.PartitionKey}), r, nil
}

// AdmitMemoryEvidence never returns details about a rejected endpoint.
func AdmitMemoryEvidence(ctx context.Context, store Store, access MemoryAccess, sources, targets []string) (MemoryRecord, error) {
	if len(sources) == 0 {
		return MemoryRecord{}, ErrGraphNotFound
	}
	var source MemoryRecord
	for _, ids := range [][]string{sources, targets} {
		for _, id := range ids {
			r, ok, err := ReadAdmittedMemory(ctx, store, access, id)
			if err != nil {
				return MemoryRecord{}, err
			}
			if !ok {
				return MemoryRecord{}, ErrGraphNotFound
			}
			if source.ID == "" {
				source = r
			}
		}
	}
	return source, nil
}

// ListRecords exposes authorized list admission at the daemon's hybrid
// boundary without changing either authority's graph traversal implementation.
func (h *HybridIndex) ListRecords(ctx context.Context, filter GraphRecordFilter, access MemoryAccess) (GraphRecordPage, error) {
	return listAdmittedRecords(ctx, h, MemoryEditorAuthority(h), filter, access)
}

type admittedQueryStoreKey struct{}

func QueryAdmittedMemory(ctx context.Context, store Store, q MemoryQuery) ([]MemoryCard, error) {
	out, err := ExplainAdmittedMemory(ctx, store, q)
	return out.Results, err
}

func ExplainAdmittedMemory(ctx context.Context, store Store, q MemoryQuery) (MemoryQueryExplanation, error) {
	access, ok := MemoryAccessFromContext(ctx)
	if !ok {
		return MemoryQueryExplanation{}, ErrGraphForbidden
	}
	if normalizeMemoryQuery(q).Mode == MemoryQueryGraph {
		if graphAuthority(store) == nil {
			return MemoryQueryExplanation{}, &GraphUnavailableError{"graph recall"}
		}
		return ExplainMemoryQuery(context.WithValue(ctx, admittedQueryStoreKey{}, store), store, q)
	}
	if _, ready := MemoryAuthorityReadiness(store); ready {
		return ExplainMemoryQuery(context.WithValue(ctx, admittedQueryStoreKey{}, store), store, q)
	}
	// Non-authoritative compatibility has no safe audit or diagnostic data.
	// Exact hydration must still agree with the active session.
	routed, intent := applyQueryIntentRouting(q)
	routed = normalizeMemoryQuery(routed)
	hits, err := AdmitMemoryHits(ctx, store, access, SearchDocs(ctx, store, routed.Query, 200))
	if err != nil {
		return MemoryQueryExplanation{}, err
	}
	cards := make([]MemoryCard, 0, routed.Limit)
	for _, h := range hits {
		r, ok, err := ReadAdmittedMemory(ctx, store, access, h.MemoryID)
		if err != nil {
			return MemoryQueryExplanation{}, err
		}
		if !ok || !matchesFilter(r.Scope, routed.Scopes) || !matchesFilter(r.Type, routed.Types) ||
			slices.ContainsFunc(routed.Tags, func(tag string) bool { return !slices.Contains(r.Tags, tag) && !slices.Contains(r.Keywords, tag) }) {
			continue
		}
		cards = append(cards, MemoryCardFromRecord(RedactMemoryRecord(r), 0, routed.IncludeSources))
		if len(cards) == routed.Limit {
			break
		}
	}
	cost := EstimateMemoryCardsTokenCost(cards)
	if routed.TokenBudget > 0 {
		cards, cost = trimCardsToTokenBudget(cards, routed.TokenBudget)
	}
	return MemoryQueryExplanation{Query: q.Query, Mode: routed.Mode, Intent: intent, Results: cards, ResultCount: len(cards), TokenCost: cost, TokenBudget: routed.TokenBudget,
		CandidateSet: MemoryCandidateSetSummary{Candidates: len(cards), ReturnedLimit: routed.Limit}}, ctx.Err()
}

// AmbiguousGraphAgentCount reports bound records that require explicit repair.
// It does not rewrite records or return private values.
func AmbiguousGraphAgentCount(ctx context.Context, store Store, agents []string) (int, error) {
	ambiguous := func(r MemoryRecord) bool {
		if r.AgentID != "" || r.LineageID == "" || r.PartitionKey == QuarantinePartitionKey || r.DeletedAt != nil {
			return false
		}
		tag, ok := RecordAgent(r)
		if !ok || tag == "" {
			return false
		}
		n := 0
		for _, id := range agents {
			if strings.EqualFold(id, tag) {
				n++
			}
		}
		return n > 1
	}
	n := 0
	switch a := graphAuthority(store).(type) {
	case *SQLiteBackend:
		rows, err := a.db.QueryContext(ctx, "SELECT COALESCE(keywords,'[]') FROM memory_records WHERE agent_id='' AND lineage_id<>'' AND deleted_at IS NULL AND partition_key<>?", QuarantinePartitionKey)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return 0, err
			}
			r := MemoryRecord{LineageID: "bound"}
			if json.Unmarshal([]byte(raw), &r.Keywords) == nil && ambiguous(r) {
				n++
			}
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
	case *JSONGraph:
		if s := a.current.Load(); s != nil {
			for _, r := range s.Records {
				if s.recordReadable(r) && ambiguous(r) {
					n++
				}
			}
		}
	}
	return n, ctx.Err()
}

// AllowsFileSurface checks the daemon's unversioned workspace/session surface.
// It does not authorize an indexed projection embedded in that surface.
func (a MemoryAccess) AllowsFileSurface(ctx context.Context, scope ScopedContext) bool {
	b := a.binding
	if b == nil || b.Operator || b.AgentID != scope.AgentID || ctx.Err() != nil || (b.Available != nil && !b.Available()) {
		return false
	}
	switch string(scope.Scope) {
	case MemoryRecordScopeUser, MemoryRecordScopeProject, MemoryRecordScopeLocal:
		if _, err := b.PartitionBinding.Key(string(scope.Scope)); err != nil {
			return false
		}
	}
	if scope.SessionID != "" && (b.SessionID != scope.SessionID || (b.SessionAllows != nil && !b.SessionAllows(ctx, b.SessionID))) {
		return false
	}
	return true
}

// AdmitsFileProjection allows native workspace notes through the surface
// check, but versioned Markdown must agree with an admitted authority version.
// A stale copy's own headers are never a source of authorization.
func AdmitsFileProjection(ctx context.Context, store Store, access MemoryAccess, path, checksum string) bool {
	raw, err := readLimitedMemoryFile(path)
	if err != nil || fileMemoryContentChecksum(raw) != checksum {
		return false
	}
	front, body, err := parseMemoryFrontmatter(raw)
	if err != nil {
		return false
	}
	var fm struct {
		ID string `yaml:"id"`
	}
	if yaml.Unmarshal(front, &fm) != nil {
		return false
	}
	if fm.ID == "" {
		return true
	}
	r, ok, err := ReadAdmittedMemory(ctx, store, access.ForPrompt(), fm.ID)
	return err == nil && ok && filepath.Clean(r.Source.FilePath) == filepath.Clean(path) && r.Text == strings.TrimSpace(string(body))
}

// AdmitAgentForget includes the v1 compatibility case, but only for an exact
// same-session target. No legacy record may acquire a graph partition here.
func AdmitAgentForget(ctx context.Context, store Store, access MemoryAccess, id string) (context.Context, MemoryRecord, error) {
	if _, ready := MemoryAuthorityReadiness(store); ready {
		return AdmitAgentMemoryTarget(ctx, store, access, id)
	}
	r, ok, err := ReadAdmittedMemory(ctx, store, access, id)
	if err != nil {
		return ctx, MemoryRecord{}, err
	}
	if !ok || r.PartitionKey != "" || access.binding.Operator || access.binding.SessionID == "" || r.Source.SessionID != access.binding.SessionID {
		return ctx, MemoryRecord{}, ErrGraphNotFound
	}
	return ctx, r, nil
}
