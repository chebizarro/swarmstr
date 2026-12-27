package memory

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

func sqliteDurableRead[T any](ctx context.Context, tx *sql.Tx, query string, scan func(graphRow) (T, error), add func(T)) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return err
		}
		add(v)
	}
	return rows.Err()
}

func scanDurableLineage(row graphRow) (MemoryLineage, error) {
	var l MemoryLineage
	var created int64
	var pinned, retired sql.NullInt64
	err := row.Scan(&l.ID, &l.PartitionKey, &l.HeadRecordID, &l.Pinned, &pinned, &l.PinnedBy, &created, &retired)
	l.CreatedAt = time.UnixMilli(created).UTC()
	l.PinnedAt = graphFromNullMS(pinned)
	l.RetiredAt = graphFromNullMS(retired)
	return l, err
}

func (b *SQLiteBackend) durableSnapshot(ctx context.Context, tx *sql.Tx) (*jsonGraphSnapshot, error) {
	s := newJSONGraphSnapshot()
	s.sqliteDraft = true
	s.denials = map[[2]string]bool{}
	s.scopedDenied = map[[3]string]bool{}
	s.forgotten = map[string]bool{}
	rows, err := tx.QueryContext(ctx, memoryRecordSelectSQL("")+` FROM memory_records r WHERE r.lineage_id<>''`)
	if err != nil {
		return nil, err
	}
	records, _ := b.scanMemoryRecordRows(rows)
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range records {
		s.Records[r.ID] = r
	}
	all := func(query string) string { q, _, _ := strings.Cut(query, " WHERE "); return q }
	for _, read := range []func() error{
		func() error {
			return sqliteDurableRead(ctx, tx, `SELECT id,partition_key,coalesce(head_record_id,''),pinned,pinned_at,coalesce(pinned_by,''),created_at,retired_at FROM memory_lineages`, scanDurableLineage, func(v MemoryLineage) { s.Lineages[v.ID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphLink), scanGraphLink, func(v MemoryLink) { s.Links[v.LinkID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphLinkRevision), scanGraphLinkRevision, func(v MemoryLinkRevision) { s.LinkRevisions[v.RevisionID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphEntity), scanGraphEntity, func(v MemoryEntity) { s.Entities[v.ID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphMention), scanGraphMention, func(v MemoryMention) { s.Mentions[v.ID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphAssignment), scanGraphAssignment, func(v MentionAssignment) { s.Assignments[v.RevisionID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, all(selectGraphDecision), scanGraphDecision, func(v EntityDecision) { s.Decisions[v.ID] = v })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, `SELECT object_kind,revision_id,record_id,role FROM memory_graph_evidence`, func(row graphRow) (v jsonGraphEvidence, err error) {
				err = row.Scan(&v.ObjectKind, &v.RevisionID, &v.RecordID, &v.Role)
				return
			}, func(v jsonGraphEvidence) { s.Evidence = append(s.Evidence, v) })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, `SELECT kind,id,created_at FROM memory_graph_denials ORDER BY kind,id`, func(row graphRow) (v jsonGraphDenial, err error) {
				var ms int64
				err = row.Scan(&v.Kind, &v.ID, &ms)
				v.CreatedAt = time.UnixMilli(ms).UTC()
				return
			}, func(v jsonGraphDenial) { s.Denials = append(s.Denials, v); s.denials[[2]string{v.Kind, v.ID}] = true })
		},
		func() error {
			return sqliteDurableRead(ctx, tx, `SELECT partition_key,kind,id,created_at FROM memory_graph_scoped_denials ORDER BY partition_key,kind,id`, func(row graphRow) (v scopedGraphDenial, err error) {
				var ms int64
				err = row.Scan(&v.PartitionKey, &v.Kind, &v.ID, &ms)
				v.CreatedAt = time.UnixMilli(ms).UTC()
				return
			}, func(v scopedGraphDenial) {
				s.ScopedDenials = append(s.ScopedDenials, v)
				s.scopedDenied[[3]string{v.PartitionKey, v.Kind, v.ID}] = true
			})
		},
		func() error {
			return sqliteDurableRead(ctx, tx, `SELECT session_id FROM forgotten_sessions ORDER BY session_id`, func(row graphRow) (v string, err error) { err = row.Scan(&v); return }, func(v string) { s.ForgottenSessions = append(s.ForgottenSessions, v); s.forgotten[v] = true })
		},
	} {
		if err := read(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (b *SQLiteBackend) importDurableGraph(ctx context.Context, binding DurableRootBinding, incoming *jsonGraphSnapshot, report *DurableGraphReport) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s, err := b.durableSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	d := durableDelta(s, incoming, binding, report)
	if !mergeDurableSnapshot(s, d) {
		return nil
	}
	if err := s.validate(); err != nil {
		return err
	}
	if err := b.writeDurableDelta(ctx, tx, s, d); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.clearCacheLocked()
	b.maintenanceWakeup.Notify()
	return nil
}

func (b *SQLiteBackend) writeDurableDelta(ctx context.Context, tx *sql.Tx, s, d *jsonGraphSnapshot) error {
	insert := func(table string, args ...any) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO "+table+" VALUES("+placeholders(len(args))+")", args...)
		return err
	}
	for _, v := range d.ScopedDenials {
		if err := insert("memory_graph_scoped_denials", v.PartitionKey, v.Kind, v.ID, v.CreatedAt.UnixMilli()); err != nil {
			return err
		}
	}
	for _, l := range d.Lineages {
		if err := insert("memory_lineages", l.ID, l.PartitionKey, graphNullID(l.HeadRecordID), boolInt(l.Pinned), graphNullMS(l.PinnedAt), graphNullID(l.PinnedBy), l.CreatedAt.UnixMilli(), graphNullMS(l.RetiredAt)); err != nil {
			return err
		}
	}
	for _, r := range d.Records {
		written, err := b.writeMemoryRecordWithExecutor(tx, r)
		if err != nil {
			return err
		}
		if !written {
			return ErrGraphConflict
		}
	}
	for _, v := range d.Links {
		if err := insert("memory_graph_links", v.LinkID, v.PartitionKey, v.Kind, v.SrcLineageID, v.DstLineageID, v.Producer, v.AssertionKey, v.HeadRevisionID); err != nil {
			return err
		}
	}
	for _, v := range d.LinkRevisions {
		if err := insert("memory_graph_link_revisions", v.RevisionID, v.LinkID, graphNullID(v.PreviousRevisionID), v.State, v.Confidence, v.CreatedAt.UnixMilli(), graphNullMS(v.ValidFrom), graphNullMS(v.ValidUntil), graphBody(v.Provenance), taintBits(v.Taint)); err != nil {
			return err
		}
	}
	for _, v := range d.Entities {
		if err := insert("memory_graph_entities", v.ID, v.PartitionKey, v.Kind, v.CreatedAt.UnixMilli(), graphBody(v.Provenance)); err != nil {
			return err
		}
	}
	for _, v := range d.Mentions {
		if err := insert("memory_graph_mentions", v.ID, v.RecordID, v.Kind, v.Label, v.NormalizedLabel, v.ByteStart, v.ByteEnd, v.Confidence, graphBody(v.Provenance), graphNullID(v.HeadAssignmentID)); err != nil {
			return err
		}
	}
	for _, v := range d.Assignments {
		if err := insert("memory_graph_assignments", v.RevisionID, v.MentionID, graphNullID(v.PreviousRevisionID), graphNullID(v.EntityID), graphNullID(v.DecisionID), v.CreatedAt.UnixMilli(), graphBody(v.Provenance)); err != nil {
			return err
		}
	}
	for _, v := range d.Decisions {
		if err := insert("memory_graph_decisions", v.ID, v.PartitionKey, v.Operation, graphNullID(v.InverseOf), v.CreatedAt.UnixMilli(), graphBody(v.Provenance), recordJSON(v.Changes)); err != nil {
			return err
		}
	}
	for _, v := range d.Evidence {
		if err := insert("memory_graph_evidence", v.ObjectKind, v.RevisionID, v.RecordID, v.Role); err != nil {
			return err
		}
	}
	for _, items := range s.aliases {
		for _, a := range items {
			if _, ok := d.Mentions[a.MentionID]; ok {
				if err := insert("memory_graph_aliases", a.EntityID, a.MentionID, a.NormalizedLabel, a.DisplayLabel); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
