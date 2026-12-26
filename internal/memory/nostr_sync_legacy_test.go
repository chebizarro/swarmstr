// Legacy plaintext protocol fixtures. Do not expose these builders or replay
// subscriptions to production; existing on-disk quarantine is independent.
package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	nostr "fiatjaf.com/nostr"
)

const (
	// MemoryNostrKindDurable uses the standard NIP-78 application-data kind for
	// durable memory sync. The d tag scopes records by namespace and record ID.
	// Shared project namespaces use latest-created_at wins; CRDT conflict
	// resolution is intentionally deferred to a later phase.
	MemoryNostrKindDurable = nostr.KindApplicationSpecificData
	MemoryNostrVersion     = 1
)

type MemoryNostrPayload struct {
	Version   int          `json:"version"`
	Namespace string       `json:"namespace"`
	Record    MemoryRecord `json:"record"`
}

type MemoryNostrIngestOptions struct {
	Namespace string
	RelayURL  string
	Now       time.Time
}

type MemoryNostrIngestResult struct {
	Ingested          bool   `json:"ingested"`
	Duplicate         bool   `json:"duplicate,omitempty"`
	Conflict          bool   `json:"conflict,omitempty"`
	ClockDriftWarning bool   `json:"clock_drift_warning,omitempty"`
	RecordID          string `json:"record_id,omitempty"`
	EventID           string `json:"event_id,omitempty"`
	RelayURL          string `json:"relay_url,omitempty"`
	WinnerID          string `json:"winner_id,omitempty"`
	LoserID           string `json:"loser_id,omitempty"`
}

type MemoryNostrReplayFilter struct {
	Namespace string
	Since     time.Time
	Until     time.Time
	Limit     int
}

type MemoryNostrReplayHandler struct {
	OnEvent  func(relayURL string, ev nostr.Event) error
	OnEOSE   func(relayURL string) error
	OnClosed func(relayURL, reason string) error
}

// MemoryNostrReplaySource is deliberately callback-based so relay replay stays
// event-driven and EOSE-aware. Production adapters can wrap real relay clients;
// tests can provide mocks without network calls.
type MemoryNostrReplaySource interface {
	ReplayMemory(ctx context.Context, filter MemoryNostrReplayFilter, handler MemoryNostrReplayHandler) error
}

type MemoryNostrReplayResult struct {
	Events     int      `json:"events"`
	Ingested   int      `json:"ingested"`
	Duplicates int      `json:"duplicates"`
	Conflicts  int      `json:"conflicts,omitempty"`
	Closed     int      `json:"closed,omitempty"`
	EOSE       int      `json:"eose"`
	Errors     []string `json:"errors,omitempty"`
}

func normalizeMemoryNostrNamespace(ns string) string {
	ns = strings.TrimSpace(strings.ToLower(ns))
	if ns == "" {
		return "default"
	}
	return ns
}

func IsDurableMemorySyncEligible(rec MemoryRecord) bool {
	if rec.PartitionKey == QuarantinePartitionKey || rec.OriginClass == MemoryOriginDurableImport || memoryMetadataBool(rec.Metadata, "durable_import") {
		return false
	}
	if rec.DeletedAt != nil || strings.TrimSpace(rec.SupersededBy) != "" {
		return false
	}
	if rec.Type == MemoryRecordTypeEpisode {
		return false
	}
	if rec.Type == MemoryRecordTypeSummary && (rec.Source.Kind == MemorySourceKindSessionSummary || memoryMetadataBool(rec.Metadata, "transient")) {
		return false
	}
	if memoryMetadataBool(rec.Metadata, "raw_episode") || memoryMetadataBool(rec.Metadata, "chatter") || memoryMetadataBool(rec.Metadata, "transient") {
		return false
	}
	if rec.Pinned || isDurableMemory(rec) || memoryRecordApproved(rec) {
		return true
	}
	return false
}

func memoryRecordApproved(rec MemoryRecord) bool {
	if rec.Metadata == nil {
		return false
	}
	if memoryMetadataBool(rec.Metadata, "approved") {
		return true
	}
	for _, key := range []string{"review_status", "status"} {
		if v, ok := rec.Metadata[key].(string); ok && strings.EqualFold(strings.TrimSpace(v), "approved") {
			return true
		}
	}
	return false
}

func memoryMetadataBool(meta map[string]any, key string) bool {
	if meta == nil {
		return false
	}
	switch v := meta[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true") || strings.EqualFold(strings.TrimSpace(v), "yes")
	default:
		return false
	}
}

func BuildMemoryNostrEvent(namespace string, rec MemoryRecord) (nostr.Event, error) {
	namespace = normalizeMemoryNostrNamespace(namespace)
	if !IsDurableMemorySyncEligible(rec) {
		return nostr.Event{}, fmt.Errorf("memory record %q is not durable-sync eligible", rec.ID)
	}
	replaceableKey := memoryNostrOutboundRecordID(rec)
	payloadRecord := rec
	payloadRecord.ID = replaceableKey
	payloadRecord.LineageID, payloadRecord.PartitionKey = "", "" // v1 carries no graph authority.
	payload := MemoryNostrPayload{Version: MemoryNostrVersion, Namespace: namespace, Record: payloadRecord}
	content, err := json.Marshal(payload)
	if err != nil {
		return nostr.Event{}, err
	}
	return nostr.Event{
		Kind:      MemoryNostrKindDurable,
		CreatedAt: nostr.Now(),
		Tags: nostr.Tags{
			{"d", namespace + ":" + replaceableKey},
			{"t", "swarmstr-memory"},
			{"namespace", namespace},
			{"record", replaceableKey},
			{"type", rec.Type},
			{"scope", rec.Scope},
		},
		Content: string(content),
	}, nil
}

func (b *SQLiteBackend) DurableMemoryNostrEvents(ctx context.Context, namespace string, limit int) ([]nostr.Event, error) {
	if b == nil {
		return nil, fmt.Errorf("sqlite backend is nil")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if err := b.ensureUnifiedSchema(); err != nil {
		return nil, err
	}
	rows, err := b.db.Query(memoryRecordSelectSQL("0.0")+`
		FROM memory_records r
		WHERE r.deleted_at IS NULL AND COALESCE(r.superseded_by, '') = '' AND NOT `+memoryRecordQuarantineSQL+` AND NOT `+memoryRecordRetiredHeadSQL+`
		ORDER BY record_pinned DESC, r.updated_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	records, _ := b.scanMemoryRecordRows(rows)
	rows.Close()
	out := make([]nostr.Event, 0, len(records))
	for _, rec := range records {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		default:
		}
		ev, err := BuildMemoryNostrEvent(namespace, rec)
		if err == nil {
			out = append(out, ev)
		}
	}
	return out, nil
}

func ValidateMemoryNostrEvent(ev nostr.Event, now time.Time) error {
	if ev.Kind != MemoryNostrKindDurable {
		return fmt.Errorf("unexpected memory nostr kind %d", ev.Kind)
	}
	if !ev.CheckID() {
		return fmt.Errorf("nostr event id failed NIP-01 verification")
	}
	if !ev.VerifySignature() {
		return fmt.Errorf("nostr event signature failed NIP-01 verification")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	created := time.Unix(int64(ev.CreatedAt), 0).UTC()
	if created.After(now.Add(10 * time.Minute)) {
		return fmt.Errorf("nostr event timestamp is too far in the future")
	}
	if created.Before(now.AddDate(-1, 0, 0)) {
		return fmt.Errorf("nostr event timestamp is too far in the past")
	}
	return nil
}

func (b *SQLiteBackend) IngestMemoryNostrEvent(ctx context.Context, ev nostr.Event, opts MemoryNostrIngestOptions) (MemoryNostrIngestResult, error) {
	if b == nil {
		return MemoryNostrIngestResult{}, fmt.Errorf("sqlite backend is nil")
	}
	namespace := normalizeMemoryNostrNamespace(opts.Namespace)
	relayURL := strings.TrimSpace(opts.RelayURL)
	if relayURL == "" {
		relayURL = "unknown"
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := ValidateMemoryNostrEvent(ev, now); err != nil {
		return MemoryNostrIngestResult{}, err
	}
	var payload MemoryNostrPayload
	if err := json.Unmarshal([]byte(ev.Content), &payload); err != nil {
		return MemoryNostrIngestResult{}, err
	}
	payload.Namespace = normalizeMemoryNostrNamespace(payload.Namespace)
	if payload.Version != MemoryNostrVersion {
		return MemoryNostrIngestResult{}, fmt.Errorf("unsupported memory nostr payload version %d", payload.Version)
	}
	if payload.Namespace != namespace || memoryNostrTagValue(ev, "namespace") != namespace {
		return MemoryNostrIngestResult{}, fmt.Errorf("memory nostr namespace mismatch")
	}
	recordTag := strings.TrimSpace(memoryNostrTagValue(ev, "record"))
	dTag := strings.TrimSpace(memoryNostrTagValue(ev, "d"))
	if recordTag == "" || recordTag != strings.TrimSpace(payload.Record.ID) {
		return MemoryNostrIngestResult{}, fmt.Errorf("memory nostr record tag mismatch")
	}
	if dTag != namespace+":"+recordTag {
		return MemoryNostrIngestResult{}, fmt.Errorf("memory nostr replaceable d tag mismatch")
	}
	if !IsDurableMemorySyncEligible(payload.Record) {
		return MemoryNostrIngestResult{}, fmt.Errorf("memory record %q is not durable-sync eligible", payload.Record.ID)
	}
	// Authentication proves who signed the v1 payload, not which local
	// resident, workspace, or session may recall it. Keep opaque event
	// revisions for inspection; never resolve a live head from them.
	eventID := ev.ID.Hex()
	recordID := StableMemoryRecordID("legacy-sync-quarantine", namespace, eventID)
	rec := memoryNostrRecordWithSource(payload.Record, recordID, namespace, ev.PubKey.Hex(), eventID, relayURL, int64(ev.CreatedAt))
	rec.Supersedes, rec.SupersededBy = nil, ""
	rec.Pinned = false
	rec.Taint.Network = true
	rec.Source.SessionID = ""
	rec, err := prepareQuarantinedRecord(rec, "legacy_sync_unbound")
	if err != nil {
		return MemoryNostrIngestResult{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryNostrIngestResult{}, err
	}
	defer tx.Rollback()
	e := sqliteGraphExecutor{backend: b, tx: tx, ctx: ctx, actor: GraphActor{ID: "system:legacy-nostr-ingest", PartitionKey: QuarantinePartitionKey, Now: now}}
	var exists bool
	if err := e.row(`SELECT EXISTS(SELECT 1 FROM memory_nostr_provenance WHERE namespace=? AND event_id=?)`, namespace, eventID).Scan(&exists); err != nil {
		return MemoryNostrIngestResult{}, err
	}
	if !exists {
		if err := e.createRecordLineage(&rec); err != nil {
			return MemoryNostrIngestResult{}, err
		}
	} else {
		// Older stores may already have accounted for the event in their
		// provenance. Replay must not construct a second record for it.
		if err := e.row(`SELECT record_id FROM memory_nostr_provenance WHERE namespace=? AND event_id=? ORDER BY relay_url LIMIT 1`, namespace, eventID).Scan(&recordID); err != nil {
			return MemoryNostrIngestResult{}, err
		}
	}
	if err := e.exec(`INSERT OR IGNORE INTO memory_nostr_provenance(namespace,event_id,relay_url,pubkey,record_id,created_at,ingested_at) VALUES(?,?,?,?,?,?,?)`,
		namespace, eventID, relayURL, ev.PubKey.Hex(), recordID, int64(ev.CreatedAt), now.Unix()); err != nil {
		return MemoryNostrIngestResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return MemoryNostrIngestResult{}, err
	}
	if !exists {
		b.clearCacheLocked()
		b.maintenanceWakeup.Notify()
	}
	return MemoryNostrIngestResult{Ingested: !exists, Duplicate: exists, RecordID: recordID, EventID: eventID, RelayURL: relayURL}, nil
}

func (b *SQLiteBackend) ReplayMemoryNostr(ctx context.Context, source MemoryNostrReplaySource, filter MemoryNostrReplayFilter) (MemoryNostrReplayResult, error) {
	if source == nil {
		return MemoryNostrReplayResult{}, fmt.Errorf("memory nostr replay source is nil")
	}
	filter.Namespace = normalizeMemoryNostrNamespace(filter.Namespace)
	var result MemoryNostrReplayResult
	err := source.ReplayMemory(ctx, filter, MemoryNostrReplayHandler{
		OnEvent: func(relayURL string, ev nostr.Event) error {
			result.Events++
			ingested, err := b.IngestMemoryNostrEvent(ctx, ev, MemoryNostrIngestOptions{Namespace: filter.Namespace, RelayURL: relayURL})
			if err != nil {
				result.Errors = append(result.Errors, err.Error())
				return nil
			}
			if ingested.Duplicate {
				result.Duplicates++
			}
			if ingested.Conflict {
				result.Conflicts++
			}
			if ingested.Ingested {
				result.Ingested++
			}
			return nil
		},
		OnEOSE: func(relayURL string) error {
			_ = relayURL
			result.EOSE++
			return nil
		},
		OnClosed: func(relayURL, reason string) error {
			_ = relayURL
			if strings.TrimSpace(reason) != "" {
				result.Errors = append(result.Errors, "closed: "+reason)
			}
			result.Closed++
			return nil
		},
	})
	return result, err
}

func memoryNostrRecordWithSource(rec MemoryRecord, id, namespace, pubkey, eventID, relayURL string, createdAt int64) MemoryRecord {
	remoteRecordID := strings.TrimSpace(rec.ID)
	rec.ID = id
	rec.Source = MemorySource{Kind: MemorySourceKindNostr, Ref: namespace, NostrEventID: eventID}
	if rec.Metadata == nil {
		rec.Metadata = map[string]any{}
	}
	rec.Metadata["nostr_record_id"] = remoteRecordID
	rec.Metadata["nostr_namespace"] = namespace
	rec.Metadata["nostr_pubkey"] = pubkey
	rec.Metadata["nostr_event_id"] = eventID
	rec.Metadata["nostr_relays"] = []string{relayURL}
	rec.Metadata["nostr_created_at"] = createdAt

	return rec
}

func (b *SQLiteBackend) MemoryNostrProvenance(ctx context.Context, namespace, eventID string) ([]string, error) {
	_ = ctx
	if b == nil {
		return nil, fmt.Errorf("sqlite backend is nil")
	}
	if err := b.ensureUnifiedSchema(); err != nil {
		return nil, err
	}
	namespace = normalizeMemoryNostrNamespace(namespace)
	eventID = strings.TrimSpace(eventID)
	rows, err := b.db.Query(`SELECT relay_url FROM memory_nostr_provenance WHERE namespace = ? AND event_id = ? ORDER BY relay_url`, namespace, eventID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var relays []string
	for rows.Next() {
		var relay string
		if rows.Scan(&relay) == nil {
			relays = append(relays, relay)
		}
	}
	return relays, rows.Err()
}

func memoryNostrTagValue(ev nostr.Event, key string) string {
	for _, tag := range ev.Tags {
		if len(tag) >= 2 && tag[0] == key {
			return strings.TrimSpace(tag[1])
		}
	}
	return ""
}

func memoryNostrOutboundRecordID(rec MemoryRecord) string {
	if rec.Metadata != nil {
		if v, ok := rec.Metadata["nostr_record_id"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(rec.ID)
}
