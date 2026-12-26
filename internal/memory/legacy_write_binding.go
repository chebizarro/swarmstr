package memory

import (
	"context"
	"slices"
	"strings"
	"time"

	"metiq/internal/store/state"
)

// LegacySessionBinding is supplied by trusted session history, never by an
// imported document. The map key may be a legacy session alias.
type LegacySessionBinding struct {
	SessionID, AgentID, OwnerPubKey, TeamID string
}

// LegacyWriteBindings is a snapshot of trusted local state for an offline
// import or repair. Missing evidence means quarantine, not the operator's ID.
type LegacyWriteBindings struct {
	AgentIDs           []string
	SoleResidentPubKey string // Verified from the local resident ledger, never the migration caller.
	Sessions           map[string]LegacySessionBinding
	Workspaces         []LegacyWorkspaceBinding
	WorkspaceIDs       *WorkspaceIdentities
}

type legacyWriteBindingsKey struct{}

func WithLegacyWriteBindings(ctx context.Context, bindings LegacyWriteBindings) context.Context {
	return context.WithValue(ctx, legacyWriteBindingsKey{}, bindings)
}

func legacyWriteBindings(ctx context.Context) LegacyWriteBindings {
	b, _ := ctx.Value(legacyWriteBindingsKey{}).(LegacyWriteBindings)
	return b
}

func legacyKeyword(keywords []string, prefix string) (string, bool) {
	val := ""
	for _, kw := range keywords {
		p, ok := strings.CutPrefix(strings.TrimSpace(kw), prefix)
		if !ok {
			continue
		}
		p = strings.TrimSpace(p)
		if p == "" || val != "" && !strings.EqualFold(val, p) {
			return "", false
		}
		val = p
	}
	return val, val != ""
}

func (b LegacyWriteBindings) resolve(rec MemoryRecord) (scope, partition, session, reason string) {
	return b.resolveLegacy(rec, b.workspaceResolver(true))
}

func (b LegacyWriteBindings) resolveLegacy(rec MemoryRecord, resolveWorkspace func(LegacyWorkspaceBinding) (string, error)) (scope, partition, session, reason string) {
	scope, ok := legacyKeyword(rec.Keywords, memoryScopeKeywordPrefix)
	if !ok {
		return "", "", "", "scope_unbound"
	}
	scope = strings.ToLower(scope)
	agentID, reason := b.matchLegacyAgent(rec.Keywords)
	if reason != "" {
		return scope, "", "", reason
	}

	trusted, ok := b.Sessions[rec.Source.SessionID]
	if ok && trusted.AgentID != agentID {
		return scope, "", "", "session_agent_mismatch"
	}
	if ok {
		session = trusted.SessionID
	}
	owner := trusted.OwnerPubKey
	if owner == "" {
		owner = b.SoleResidentPubKey
	}
	binding := PartitionBinding{AgentID: agentID, OwnerPubKey: owner, SessionID: session}
	switch scope {
	case MemoryRecordScopeProject:
		matched, why := BindLegacyWorkspace(rec.Keywords, b.Workspaces)
		if why != "" {
			return scope, "", session, string(why)
		}
		if matched.Workspace.AgentID != "" && matched.Workspace.AgentID != agentID {
			return scope, "", session, "workspace_agent_mismatch"
		}
		binding.WorkspaceID = matched.ID
		if _, err := binding.Key(MemoryRecordScopeUser); err != nil {
			return scope, "", session, "partition_unbound"
		}
		if binding.WorkspaceID == "" {
			var err error
			binding.WorkspaceID, err = resolveWorkspace(matched)
			if err != nil || binding.WorkspaceID == "" {
				return scope, "", session, "workspace_unavailable"
			}
		}
	case MemoryRecordScopeLocal, MemoryRecordScopeSession:
		if session == "" {
			return scope, "", "", "session_unbound"
		}
	case MemoryRecordScopeTeam:
		if trusted.TeamID == "" {
			return scope, "", session, "team_unbound"
		}
		key, err := encodePartitionKey(scope, trusted.TeamID)
		if err != nil {
			return scope, "", session, "team_unbound"
		}
		return scope, key, session, ""
	case MemoryRecordScopeUser, MemoryRecordScopeAgent:
	default:
		return scope, "", session, "scope_unbound"
	}
	key, err := binding.Key(scope)
	if err != nil {
		return scope, "", session, "partition_unbound"
	}
	return scope, key, session, ""
}

func (b LegacyWriteBindings) matchLegacyAgent(keywords []string) (string, string) {
	claim, ok := legacyKeyword(keywords, memoryScopeAgentKeyword)
	if !ok {
		return "", "agent_unbound"
	}
	agentID := ""
	for _, candidate := range b.AgentIDs {
		if !strings.EqualFold(claim, candidate) {
			continue
		}
		if agentID != "" && agentID != candidate {
			return "", "agent_ambiguous"
		}
		agentID = candidate
	}
	if agentID == "" {
		return "", "agent_unmatched"
	}
	return agentID, ""
}

// Scope consumers still consult the legacy tags. Restore the exact spelling
// of the identifiers we proved rather than carrying forward a case-folded
// agent ID or path as though it were authoritative.
func (b LegacyWriteBindings) canonicalMigrationKeywords(rec MemoryRecord) []string {
	out := slices.DeleteFunc(slices.Clone(rec.Keywords), func(keyword string) bool {
		word := strings.TrimSpace(keyword)
		return strings.HasPrefix(word, memoryScopeKeywordPrefix) || strings.HasPrefix(word, memoryScopeAgentKeyword) || strings.HasPrefix(word, memoryScopeWorkspaceKeyword)
	})
	agentID, _ := b.matchLegacyAgent(rec.Keywords)
	out = append(out, memoryScopeKeywordPrefix+rec.Scope, memoryScopeAgentKeyword+agentID)
	if rec.Scope == MemoryRecordScopeProject {
		slot, _ := BindLegacyWorkspace(rec.Keywords, b.Workspaces)
		out = append(out, memoryScopeWorkspaceKeyword+strings.TrimSpace(slot.Workspace.Path))
	}
	return out
}

func (b LegacyWriteBindings) workspaceResolver(mint bool) func(LegacyWorkspaceBinding) (string, error) {
	return func(match LegacyWorkspaceBinding) (string, error) {
		if b.WorkspaceIDs == nil {
			return "", nil
		}
		id, err := b.WorkspaceIDs.resolve(match.Workspace, mint)
		if id == "" && err == nil && !mint {
			// A synthetic ID is used only in the preview to group the slot.
			id = StableMemoryRecordID("legacy-preview-workspace", match.Workspace.AgentID)
		}
		return id, err
	}
}

func prepareLegacyRecord(ctx context.Context, rec MemoryRecord) (MemoryRecord, error) {
	bindings := legacyWriteBindings(ctx)
	scope, key, session, reason := bindings.resolve(rec)
	rec.AgentID = ""
	// Only verified session aliases are used for partition authority. Preserve
	// the original legacy attribution for erasure/migration when quarantined.
	if reason != "" {
		return prepareQuarantinedRecord(rec, reason)
	}
	rec.Scope, rec.PartitionKey, rec.LineageID, rec.Source.SessionID = scope, key, "", session
	rec.AgentID, _ = bindings.matchLegacyAgent(rec.Keywords)
	return NormalizeMemoryRecord(rec)
}

// ImportLegacyMemoryDoc is the explicit offline import boundary. It does not
// treat a configured operator, arbitrary document metadata, or a producer
// name as evidence of ownership. Quarantine never gets a legacy search copy.
func (b *SQLiteBackend) ImportLegacyMemoryDoc(ctx context.Context, doc state.MemoryDoc) error {
	return b.importLegacyMemoryDoc(ctx, doc, "system:legacy-import")
}

func (b *SQLiteBackend) importLegacyMemoryDoc(ctx context.Context, doc state.MemoryDoc, actorID string) error {
	return b.importLegacyMemoryRecord(ctx, MemoryRecordFromDoc(doc), &doc, actorID)
}

func (b *SQLiteBackend) importLegacyMemoryRecord(ctx context.Context, record MemoryRecord, doc *state.MemoryDoc, actorID string) error {
	if doc != nil {
		normalized, err := NormalizeMemoryDocProvenance(*doc)
		if err != nil {
			return err
		}
		doc = &normalized
		record = MemoryRecordFromDoc(normalized)
	}
	if graphID(record.ID) == "" {
		return invalidGraph("legacy import requires a record ID")
	}
	rec, err := prepareLegacyRecord(ctx, record)
	if err != nil {
		return err
	}
	rec.Metadata = cloneMetadata(rec.Metadata)
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	rec.Metadata["legacy_write_actor"] = actorID
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	e := sqliteGraphExecutor{backend: b, ctx: ctx, tx: tx, actor: GraphActor{ID: actorID, PartitionKey: rec.PartitionKey, Now: time.Now().UTC()}}
	prior, found, err := b.readMemoryRecord(ctx, tx, rec.ID)
	if err != nil {
		return err
	}
	if found {
		if doc != nil && doc.Unix == 0 {
			rec.CreatedAt, rec.UpdatedAt, rec.ValidFrom = prior.CreatedAt, prior.UpdatedAt, prior.ValidFrom
		}
		// Compare immutable content in storage precision; never rewrite an
		// existing ID to gain a different binding or to replay stale lifecycle.
		prior.LineageID = ""
		prior.Pinned = rec.Pinned
		prior.EmbeddingModel, prior.EmbeddingVersion = rec.EmbeddingModel, rec.EmbeddingVersion
		rec.CreatedAt = rec.CreatedAt.UTC().Truncate(time.Second)
		rec.UpdatedAt = rec.UpdatedAt.UTC().Truncate(time.Second)
		rec.ValidFrom = rec.ValidFrom.UTC().Truncate(time.Second)
		if rec.ValidUntil != nil {
			until := rec.ValidUntil.UTC().Truncate(time.Second)
			rec.ValidUntil = &until
		}
		if rec.DeletedAt != nil {
			deleted := rec.DeletedAt.UTC().Truncate(time.Second)
			rec.DeletedAt = &deleted
		}
		if recordJSON(prior) != recordJSON(rec) {
			return ErrGraphConflict
		}
		return nil
	}
	if err := e.createRecordLineage(&rec); err != nil {
		return err
	}
	if doc != nil && rec.PartitionKey != QuarantinePartitionKey {
		doc.SessionID = rec.Source.SessionID
		if doc.Unix == 0 {
			doc.Unix = rec.CreatedAt.Unix()
		}
		if _, err := insertMemoryChunkWithExecutor(tx, *doc); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return nil
}
