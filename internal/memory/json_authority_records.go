package memory

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

func (g *JSONGraph) UpdateMemoryRecord(ctx context.Context, id string, patch map[string]any) (MemoryRecord, error) {
	actor, ok := memoryWriteActor(ctx)
	if !ok {
		return MemoryRecord{}, ErrGraphForbidden
	}
	receipt, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: ReviseGraphRecord{ExpectedRecordID: id, Patch: patch}}, actor)
	if err != nil {
		return MemoryRecord{}, err
	}
	for _, c := range receipt.Changed {
		if c.Kind == "record" && c.Before == nil && c.After != nil {
			id = c.ID
			break
		}
	}
	r, found, err := g.GetMemoryRecord(ctx, id)
	if err == nil && !found {
		err = ErrGraphNotFound
	}
	return r, err
}
func (g *JSONGraph) ForgetMemoryRecord(ctx context.Context, id, mode string) (bool, error) {
	actor, ok := memoryWriteActor(ctx)
	if !ok {
		return false, ErrGraphForbidden
	}
	r, err := g.ApplyGraphMutation(ctx, GraphMutation{Change: ForgetGraphRecord{RecordID: id, Mode: mode}}, actor)
	if errors.Is(err, ErrGraphNotFound) {
		return false, nil
	}
	return len(r.Changed) != 0, err
}

func (s *jsonGraphSnapshot) activeRecord(r MemoryRecord, now time.Time) bool {
	l, ok := s.Lineages[r.LineageID]
	return ok && l.HeadRecordID == r.ID && l.RetiredAt == nil && r.DeletedAt == nil && r.SupersededBy == "" &&
		(r.ValidFrom.IsZero() || !now.Before(r.ValidFrom)) &&
		(r.ValidUntil == nil || r.ValidUntil.Unix() == 0 || now.Before(*r.ValidUntil))
}
func (s *jsonGraphSnapshot) recordReadable(r MemoryRecord) bool {
	l := s.Lineages[r.LineageID]
	if l.RetiredAt != nil && l.HeadRecordID != r.ID && s.Records[l.HeadRecordID].DeletedAt != nil {
		return false
	}
	return r.PartitionKey != "" && r.PartitionKey != QuarantinePartitionKey && !s.forgotten[r.Source.SessionID] &&
		!s.denials[[2]string{"record", r.ID}] && !s.denials[[2]string{"lineage", r.LineageID}]
}

func (g *JSONGraph) QueryMemoryRecords(ctx context.Context, q MemoryQuery) ([]MemoryCard, error) {
	explanation, err := g.ExplainMemoryQuery(ctx, q)
	return explanation.Results, err
}

// Portable typed queries scan one committed snapshot. Projections never
// supply results (including empty/error fallbacks).
func (g *JSONGraph) ExplainMemoryQuery(ctx context.Context, q MemoryQuery) (MemoryQueryExplanation, error) {
	if normalizeMemoryQuery(q).Mode == MemoryQueryGraph {
		store, _ := ctx.Value(admittedQueryStoreKey{}).(*HybridIndex)
		return explainGraphRecall(ctx, g, q, portableRecallVectors(store))
	}
	s := g.current.Load()
	if s == nil {
		return MemoryQueryExplanation{}, os.ErrClosed
	}
	routed, intent := applyQueryIntentRouting(q)
	routed = normalizeMemoryQuery(routed)
	search := strings.TrimSpace(intent.SearchQuery)
	if search == "" {
		search = routed.Query
	}
	now := time.Now().UTC()
	access, restricted := MemoryAccessFromContext(ctx)
	access = access.ForHistory(routed.Mode == "audit")
	accessStore, _ := ctx.Value(admittedQueryStoreKey{}).(Store)
	ranked, err := s.lexicalRanks(ctx, routed, search, intent, now, func(r MemoryRecord) bool {
		return !restricted || (!MemoryEditorBlocked(accessStore, r) && access.Allows(ctx, r))
	})
	if err != nil {
		return MemoryQueryExplanation{}, err
	}
	cards := make([]MemoryCard, 0, min(len(ranked), routed.Limit))
	for _, item := range ranked[:min(len(ranked), routed.Limit)] {
		r := item.Record
		if restricted {
			latest, ok, err := readAdmittedMemory(ctx, access, r.ID, g.GetMemoryRecord, g, func(r MemoryRecord) bool { return MemoryEditorBlocked(accessStore, r) })
			if err != nil {
				return MemoryQueryExplanation{}, err
			}
			if !ok {
				continue
			}
			r = RedactMemoryRecord(latest)
		}
		r.Tags = slices.Clone(r.Tags)
		card := MemoryCardFromRecord(r, item.Score, routed.IncludeSources)
		if routed.IncludeDebug {
			why := item.Why
			card.Why = &why
		}
		cards = append(cards, card)
	}
	tokenCost := EstimateMemoryCardsTokenCost(cards)
	if routed.TokenBudget > 0 {
		cards, tokenCost = trimCardsToTokenBudget(cards, routed.TokenBudget)
	}
	return MemoryQueryExplanation{Query: routed.Query, SearchQuery: search, Mode: routed.Mode, Intent: intent,
		Filters: map[string]any{"scope": routed.Scopes, "types": routed.Types, "tags": routed.Tags},
		Weights: normalizeRankingWeights(routed.RankingWeights), ResultCount: len(cards), TokenCost: tokenCost, TokenBudget: routed.TokenBudget, Results: cards,
		CandidateSet: MemoryCandidateSetSummary{Candidates: len(ranked), ReturnedLimit: routed.Limit}}, ctx.Err()
}

func (s *jsonGraphSnapshot) lexicalRanks(ctx context.Context, routed MemoryQuery, search string, intent QueryIntent, now time.Time, admit func(MemoryRecord) bool) ([]memoryRankedRecord, error) {
	tokens := tokenizeFTSQuery(search)
	var records []MemoryRecord
	for id := range s.Records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, _ := s.readRecord(id)
		if !s.recordReadable(r) || (routed.Mode != "audit" && !s.activeRecord(r, now)) ||
			!matchesFilter(r.Scope, routed.Scopes) || !matchesFilter(r.Type, routed.Types) ||
			(routed.SessionID != "" && (r.Scope == MemoryRecordScopeSession || r.Scope == MemoryRecordScopeLocal) && r.Source.SessionID != routed.SessionID) {
			continue
		}
		if slices.ContainsFunc(routed.Tags, func(tag string) bool { return !slices.Contains(r.Tags, tag) && !slices.Contains(r.Keywords, tag) }) {
			continue
		}
		if routed.Mode != "recent" && len(tokens) > 0 {
			hay := strings.ToLower(r.Text + " " + r.Summary + " " + r.Subject + " " + strings.Join(r.Keywords, " ") + " " + strings.Join(r.Tags, " "))
			if !slices.ContainsFunc(tokens, func(token string) bool { return strings.Contains(hay, token) }) {
				continue
			}
		}
		if !admit(r) {
			continue
		}
		records = append(records, r)
	}
	ranked := rankMemoryRecords(records, nil, routed, intent, now)
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if routed.Mode != "recent" && a.Score != b.Score {
			return a.Score > b.Score
		}
		if !a.Record.UpdatedAt.Equal(b.Record.UpdatedAt) {
			return a.Record.UpdatedAt.After(b.Record.UpdatedAt)
		}
		return a.Record.ID < b.Record.ID
	})
	return ranked, ctx.Err()
}

func (g *JSONGraph) MemoryStats(ctx context.Context) (MemoryStatsReport, error) {
	s := g.current.Load()
	if s == nil {
		return MemoryStatsReport{}, os.ErrClosed
	}
	result := MemoryStatsReport{Backend: "json", ByType: map[string]int{}, ByScope: map[string]int{}}
	sessions := map[string]struct{}{}
	now := time.Now().UTC()
	for id := range s.Records {
		if err := ctx.Err(); err != nil {
			return MemoryStatsReport{}, err
		}
		r, _ := s.readRecord(id)
		if !s.recordReadable(r) {
			continue
		}
		result.TotalRecords++
		result.ByType[r.Type]++
		result.ByScope[r.Scope]++
		if r.Source.SessionID != "" {
			sessions[r.Source.SessionID] = struct{}{}
		}
		if s.activeRecord(r, now) {
			result.ActiveRecords++
		}
		if r.DeletedAt != nil {
			result.Deleted++
		}
		if r.SupersededBy != "" {
			result.Superseded++
		}
		if r.ValidUntil != nil && r.ValidUntil.Unix() != 0 && !now.Before(*r.ValidUntil) {
			result.Expired++
		}
		if r.Pinned {
			result.Pinned++
		}
		if isDurableMemory(r) {
			result.Durable++
		}
	}
	result.Sessions = len(sessions)
	return result, ctx.Err()
}

func (g *JSONGraph) MemoryEditorHead(ctx context.Context, lineage string) (MemoryRecord, bool, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return MemoryRecord{}, false, os.ErrClosed
	}
	return s.memoryEditorHead(ctx, graphEditorTime(ctx), lineage)
}

func (s *jsonGraphSnapshot) memoryEditorHead(ctx context.Context, now time.Time, lineage string) (MemoryRecord, bool, error) {
	r, ok := s.readRecord(s.Lineages[lineage].HeadRecordID)
	if !ok || !s.recordReadable(r) || !s.activeRecord(r, now) {
		return MemoryRecord{}, false, ctx.Err()
	}
	return copyJSONGraphRecord(r)
}

func (g *JSONGraph) memoryEditorHeadBatch(ctx context.Context, lineages []string) ([]MemoryRecord, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return nil, os.ErrClosed
	}
	now := graphEditorTime(ctx)
	rows := make([]MemoryRecord, 0, len(lineages))
	for _, id := range lineages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, ok, err := s.memoryEditorHead(ctx, now, id)
		if err != nil {
			return nil, err
		}
		if ok {
			rows = append(rows, r)
		}
	}
	return rows, ctx.Err()
}

func (g *JSONGraph) MemoryEditorPage(ctx context.Context, filter GraphRecordFilter) ([]MemoryRecord, error) {
	s := g.graphEditorSnapshot(ctx)
	if s == nil {
		return nil, os.ErrClosed
	}
	return s.memoryEditorPage(ctx, graphEditorTime(ctx), filter)
}

func (s *jsonGraphSnapshot) memoryEditorPage(ctx context.Context, now time.Time, filter GraphRecordFilter) ([]MemoryRecord, error) {
	var results []MemoryRecord
	// The portable store can scan its in-memory snapshot, but returns only the
	// requested batch. Keep the ordered lineage index derived from the snapshot.
	after := filter.AfterLineageID
	ids := s.lineageIDs
	var start int
	if filter.recent {
		ids = s.recentLineageIDs
		if after != "" {
			start, _ = slices.BinarySearchFunc(ids, after, func(id, anchor string) int {
				return compareRecentMemory(id, s.editorUpdatedAt(id), anchor, filter.afterUpdatedAt)
			})
		}
	} else {
		start, _ = slices.BinarySearch(ids, after)
	}
	for _, id := range ids[start:] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if id == after {
			continue
		}
		r, ok := s.readRecord(s.Lineages[id].HeadRecordID)
		if !ok || !s.recordReadable(r) || !s.activeRecord(r, now) || !matchesGraphRecordFilter(r, filter) {
			continue
		}
		if filter.headKeys {
			r = MemoryRecord{ID: r.ID, LineageID: r.LineageID, PartitionKey: r.PartitionKey, AgentID: r.AgentID,
				Scope: r.Scope, Keywords: slices.Clone(r.Keywords), Source: MemorySource{SessionID: r.Source.SessionID}}
		} else {
			var err error
			r, _, err = copyJSONGraphRecord(r)
			if err != nil {
				return nil, err
			}
		}
		results = append(results, r)
		if len(results) == filter.Limit {
			break
		}
	}
	return results, ctx.Err()
}

func (s *jsonGraphSnapshot) editorUpdatedAt(lineage string) time.Time {
	return s.Records[s.Lineages[lineage].HeadRecordID].UpdatedAt
}

func compareRecentMemory(aID string, aTime time.Time, bID string, bTime time.Time) int {
	if d := bTime.Compare(aTime); d != 0 {
		return d
	}
	return strings.Compare(aID, bID)
}

func (s *jsonGraphSnapshot) graphDiagnostics(ctx context.Context) (*MemoryGraphDiagnostics, error) {
	d := &MemoryGraphDiagnostics{QuarantinedRecords: map[string]int{}, QuarantinedAssertions: map[string]int{}}
	for _, l := range s.Lineages {
		r, ok := s.Records[l.HeadRecordID]
		if (l.HeadRecordID == "" && l.RetiredAt == nil) || (l.HeadRecordID != "" && (!ok || r.LineageID != l.ID || r.PartitionKey != l.PartitionKey)) {
			d.Consistency.DanglingHeads++
		}
	}
	for _, r := range s.Records {
		l, ok := s.Lineages[r.LineageID]
		if r.PartitionKey == "" || !ok || l.PartitionKey != r.PartitionKey {
			d.Consistency.UnboundVersions++
		}
		if r.PartitionKey == QuarantinePartitionKey || r.PartitionKey == "" {
			reason, _ := r.Metadata["quarantine_reason"].(string)
			if reason == "" {
				reason = "unspecified"
			}
			d.QuarantinedRecords[reason]++
		}
	}
	crossed := map[string]bool{}
	for _, e := range s.Evidence {
		r, ok := s.Records[e.RecordID]
		if !ok {
			d.Consistency.MissingVersions++
			continue
		}
		if e.ObjectKind == "link" {
			if l, ok := s.Links[s.LinkRevisions[e.RevisionID].LinkID]; ok && l.PartitionKey != r.PartitionKey {
				crossed[l.LinkID] = true
			}
		}
	}
	for id, l := range s.Links {
		src, srcOK := s.Lineages[l.SrcLineageID]
		dst, dstOK := s.Lineages[l.DstLineageID]
		if !srcOK || !dstOK || s.LinkRevisions[l.HeadRevisionID].LinkID != id {
			d.Consistency.DanglingLinks++
		}
		if srcOK && dstOK && (src.PartitionKey != l.PartitionKey || dst.PartitionKey != l.PartitionKey || l.PartitionKey == QuarantinePartitionKey || crossed[id]) {
			d.Consistency.CrossPartitionLinks++
		}
	}
	for _, a := range s.QuarantinedAssertions {
		d.QuarantinedAssertions[a.Reason]++
	}
	return d, ctx.Err()
}

func (g *JSONGraph) jsonGraphStatus(ctx context.Context) (GraphStatus, error) {
	if err := ctx.Err(); err != nil {
		return GraphStatus{}, err
	}
	s := g.current.Load()
	if s == nil {
		return GraphStatus{Authority: "unavailable", Reason: "closed"}, nil
	}
	status := GraphStatus{Authority: "json", Ready: true, SchemaVersion: s.SchemaVersion, MigrationState: "complete", SyncHealth: "not_implemented", EnrichmentHealth: "idle"}
	for _, w := range s.Work {
		if w.Kind == GraphWorkProjection {
			status.ProjectionLag++
		}
		if w.Kind == GraphWorkEnrichment {
			j, err := decodeEnrichmentJob(w)
			if err == nil && j.Status == enrichInvalid {
				addEnrichmentInvalid(&status, w.LastError, 1)
			}
		}
	}
	curation, err := s.curationDiagnostics()
	if err != nil {
		return status, err
	}
	status.Curation = curation
	status.Curation.Disabled = g.graphCurationDisabled()
	d, err := s.graphDiagnostics(ctx)
	status.MemoryGraphDiagnostics = d
	return status, err
}

func (s *jsonGraphSnapshot) indexLineageIDs() {
	s.indexCurationSubjects()
	s.lineageIDs = slices.Sorted(maps.Keys(s.Lineages))
	s.recentLineageIDs = slices.Clone(s.lineageIDs)
	slices.SortFunc(s.recentLineageIDs, func(a, b string) int {
		return compareRecentMemory(a, s.editorUpdatedAt(a), b, s.editorUpdatedAt(b))
	})
}
