package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"time"
	"unicode/utf8"
)

const selectGraphEntity = `SELECT id,partition_key,kind,created_at,provenance_json FROM memory_graph_entities WHERE id=?`

func scanGraphEntity(row graphRow) (MemoryEntity, error) {
	var v MemoryEntity
	var ms int64
	var body string
	if err := row.Scan(&v.ID, &v.PartitionKey, &v.Kind, &ms, &body); err != nil {
		return v, err
	}
	v.CreatedAt = time.UnixMilli(ms).UTC()
	return v, json.Unmarshal([]byte(body), &v.Provenance)
}

func (e *sqliteGraphExecutor) putEntity(v MemoryEntity) (bool, error) {
	actual, err := scanGraphEntity(e.row(selectGraphEntity, v.ID))
	switch {
	case err == nil:
		if actual.PartitionKey != e.actor.PartitionKey {
			return false, ErrGraphNotFound
		}
		if !reflect.DeepEqual(actual, v) {
			return false, ErrGraphConflict
		}
		return false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if err := e.insert(`INSERT INTO memory_graph_entities(id,partition_key,kind,created_at,provenance_json) VALUES(?,?,?,?,?)`,
		v.ID, v.PartitionKey, v.Kind, v.CreatedAt.UnixMilli(), graphBody(v.Provenance)); err != nil {
		return false, err
	}
	if err := e.evidence(v.Provenance, "entity", v.ID); err != nil {
		return false, err
	}
	// An entity alone is not yet visible; assignment receipts carry support.
	e.changed("entity", v.ID, nil, nil)
	return true, nil
}

const selectGraphMention = `SELECT id,record_id,kind,label,normalized_label,byte_start,byte_end,confidence,provenance_json,
 coalesce(head_assignment_id,'') FROM memory_graph_mentions WHERE id=?`

func scanGraphMention(row graphRow) (MemoryMention, error) {
	var v MemoryMention
	var body string
	if err := row.Scan(&v.ID, &v.RecordID, &v.Kind, &v.Label, &v.NormalizedLabel, &v.ByteStart, &v.ByteEnd,
		&v.Confidence, &body, &v.HeadAssignmentID); err != nil {
		return v, err
	}
	return v, json.Unmarshal([]byte(body), &v.Provenance)
}

func (e *sqliteGraphExecutor) mentionPartition(recordID string) error {
	var partition string
	if err := e.row(`SELECT partition_key FROM memory_records WHERE id=?`, recordID).Scan(&partition); err != nil {
		return graphMissing(err)
	}
	if partition != e.actor.PartitionKey {
		return ErrGraphNotFound
	}
	return nil
}

func (e *sqliteGraphExecutor) putMention(v MemoryMention) error {
	actual, err := scanGraphMention(e.row(selectGraphMention, v.ID))
	switch {
	case err == nil:
		if err := e.mentionPartition(actual.RecordID); err != nil {
			return err
		}
		actual.HeadAssignmentID = ""
		if !reflect.DeepEqual(actual, v) {
			return ErrGraphConflict
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	r, err := e.record(v.RecordID, false)
	if err != nil {
		return err
	}
	if v.ByteEnd > len(r.text) || !utf8.ValidString(r.text[v.ByteStart:v.ByteEnd]) ||
		r.text[v.ByteStart:v.ByteEnd] != v.Label {
		return invalidGraph("span does not match record")
	}
	if err := e.insert(`INSERT INTO memory_graph_mentions(id,record_id,kind,label,normalized_label,byte_start,byte_end,confidence,provenance_json)
  VALUES(?,?,?,?,?,?,?,?,?)`, v.ID, v.RecordID, v.Kind, v.Label, v.NormalizedLabel, v.ByteStart, v.ByteEnd, v.Confidence,
		graphBody(v.Provenance)); err != nil {
		return err
	}
	if err := e.evidence(v.Provenance, "mention", v.ID, v.RecordID); err != nil {
		return err
	}
	e.changed("mention", v.ID, nil, e.visibility(v.RecordID))
	return nil
}

const selectGraphAssignment = `SELECT revision_id,mention_id,coalesce(previous_revision_id,''),coalesce(entity_id,''),
 coalesce(decision_id,''),created_at,provenance_json FROM memory_graph_assignments WHERE revision_id=?`

func scanGraphAssignment(row graphRow) (MentionAssignment, error) {
	var v MentionAssignment
	var ms int64
	var body string
	if err := row.Scan(&v.RevisionID, &v.MentionID, &v.PreviousRevisionID, &v.EntityID, &v.DecisionID, &ms, &body); err != nil {
		return v, err
	}
	v.CreatedAt = time.UnixMilli(ms).UTC()
	return v, json.Unmarshal([]byte(body), &v.Provenance)
}

func (e *sqliteGraphExecutor) putAssignment(v MentionAssignment, inDecision bool) error {
	m, err := scanGraphMention(e.row(selectGraphMention, v.MentionID))
	if err != nil {
		return graphMissing(err)
	}
	if err := e.mentionPartition(m.RecordID); err != nil {
		return err
	}
	actual, err := scanGraphAssignment(e.row(selectGraphAssignment, v.RevisionID))
	switch {
	case err == nil:
		if !reflect.DeepEqual(actual, v) || inDecision {
			return ErrGraphConflict
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if _, err := e.record(m.RecordID, true); err != nil {
		return err
	}
	if m.HeadAssignmentID != v.PreviousRevisionID {
		return ErrGraphConflict
	}
	var old MentionAssignment
	if m.HeadAssignmentID != "" {
		old, err = scanGraphAssignment(e.row(selectGraphAssignment, m.HeadAssignmentID))
		if err != nil {
			return err
		}
		if old.MentionID != m.ID {
			return ErrGraphConflict
		}
		if !inDecision && old.EntityID != "" && old.EntityID != v.EntityID {
			return invalidGraph("changing an assigned entity requires a decision")
		}
	}
	if v.EntityID != "" {
		var kind EntityKind
		if err := e.row(`SELECT kind FROM memory_graph_entities WHERE id=? AND partition_key=?`, v.EntityID, e.actor.PartitionKey).Scan(&kind); err != nil {
			return graphMissing(err)
		}
		if kind != m.Kind {
			return invalidGraph("assignment entity kind does not match mention")
		}
	}
	if err := e.insert(`INSERT INTO memory_graph_assignments(revision_id,mention_id,previous_revision_id,entity_id,decision_id,created_at,provenance_json)
 VALUES(?,?,?,?,?,?,?)`, v.RevisionID, v.MentionID, graphNullID(v.PreviousRevisionID), graphNullID(v.EntityID), graphNullID(v.DecisionID),
		v.CreatedAt.UnixMilli(), graphBody(v.Provenance)); err != nil {
		return err
	}
	if err := e.evidence(v.Provenance, "assignment", v.RevisionID, m.RecordID); err != nil {
		return err
	}
	if err := graphOneRow(e.tx.ExecContext(e.ctx, `UPDATE memory_graph_mentions SET head_assignment_id=? WHERE id=? AND head_assignment_id IS ?`,
		v.RevisionID, m.ID, graphNullID(v.PreviousRevisionID))); err != nil {
		return err
	}
	if err := e.exec(`DELETE FROM memory_graph_aliases WHERE mention_id=?`, m.ID); err != nil {
		return err
	}
	if v.EntityID != "" {
		if err := e.exec(`INSERT INTO memory_graph_aliases(entity_id,mention_id,normalized_label,display_label) VALUES(?,?,?,?)`,
			v.EntityID, m.ID, m.NormalizedLabel, m.Label); err != nil {
			return err
		}
	}
	var before *GraphVisibility
	if old.RevisionID != "" {
		before = e.visibility(m.RecordID)
	}
	e.changed("assignment", m.ID, before, e.visibility(m.RecordID))
	if old.EntityID != v.EntityID {
		if old.EntityID != "" {
			e.changed("entity", old.EntityID, e.visibility(m.RecordID), nil)
		}
		if v.EntityID != "" {
			e.changed("entity", v.EntityID, nil, e.visibility(m.RecordID))
		}
	}
	return nil
}

func (e *sqliteGraphExecutor) putMentions(v PutGraphMentions) error {
	if v.Entity != nil {
		if _, err := e.putEntity(*v.Entity); err != nil {
			return err
		}
	}
	for _, m := range v.Mentions {
		if err := e.putMention(m); err != nil {
			return err
		}
	}
	for _, a := range v.Assignments {
		if err := e.putAssignment(a, false); err != nil {
			return err
		}
	}
	return nil
}

const selectGraphDecision = `SELECT id,partition_key,operation,coalesce(inverse_of,''),created_at,provenance_json,changes_json
 FROM memory_graph_decisions WHERE id=?`

func scanGraphDecision(row graphRow) (EntityDecision, error) {
	var d EntityDecision
	var ms int64
	var prov, changes string
	if err := row.Scan(&d.ID, &d.PartitionKey, &d.Operation, &d.InverseOf, &ms, &prov, &changes); err != nil {
		return d, err
	}
	d.CreatedAt = time.UnixMilli(ms).UTC()
	if err := json.Unmarshal([]byte(prov), &d.Provenance); err != nil {
		return d, err
	}
	return d, json.Unmarshal([]byte(changes), &d.Changes)
}

func (e *sqliteGraphExecutor) resolve(v ResolveGraphAssignments) error {
	d := v.Decision
	actual, err := scanGraphDecision(e.row(selectGraphDecision, d.ID))
	switch {
	case err == nil:
		if actual.PartitionKey != d.PartitionKey {
			return ErrGraphNotFound
		}
		if !reflect.DeepEqual(actual, d) {
			return ErrGraphConflict
		}
		if v.NewEntity != nil {
			existing, err := scanGraphEntity(e.row(selectGraphEntity, d.Changes[0].After.EntityID))
			if err != nil {
				return graphMissing(err)
			}
			if !reflect.DeepEqual(existing, *v.NewEntity) {
				return ErrGraphConflict
			}
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	target := d.Changes[0].After.EntityID
	if d.Operation != EntityUndo {
		if target == "" || (v.NewEntity != nil && target != v.NewEntity.ID) {
			return invalidGraph("decision target")
		}
		for _, change := range d.Changes {
			if change.After.EntityID != target {
				return invalidGraph("mixed decision targets")
			}
		}
	} else {
		old, err := scanGraphDecision(e.row(selectGraphDecision, d.InverseOf))
		if err != nil {
			return graphMissing(err)
		}
		if old.PartitionKey != d.PartitionKey {
			return ErrGraphNotFound
		}
		if len(old.Changes) != len(d.Changes) {
			return invalidGraph("undo must cover the decision batch")
		}
		for i, c := range d.Changes {
			if !reflect.DeepEqual(c.Before, old.Changes[i].After) || c.After.EntityID != old.Changes[i].Before.EntityID {
				return ErrGraphConflict
			}
		}
	}
	if v.NewEntity != nil {
		inserted, err := e.putEntity(*v.NewEntity)
		if err != nil {
			return err
		}
		if !inserted {
			return ErrGraphConflict
		}
	}
	body, err := json.Marshal(d.Changes)
	if err != nil {
		return invalidGraph("decision encoding: " + err.Error())
	}
	if err := e.insert(`INSERT INTO memory_graph_decisions(id,partition_key,operation,inverse_of,created_at,provenance_json,changes_json)
  VALUES(?,?,?,?,?,?,?)`, d.ID, d.PartitionKey, d.Operation, graphNullID(d.InverseOf), d.CreatedAt.UnixMilli(),
		graphBody(d.Provenance), string(body)); err != nil {
		return err
	}
	var records []string
	for _, c := range d.Changes {
		if c.Before.RevisionID != "" {
			prior, err := scanGraphAssignment(e.row(selectGraphAssignment, c.Before.RevisionID))
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGraphConflict
			}
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(prior, c.Before) {
				return ErrGraphConflict
			}
		}
		if err := e.putAssignment(c.After, true); err != nil {
			return err
		}
		// Include the changed mention's exact source version in the receipt.
		var recordID string
		if err := e.row(`SELECT record_id FROM memory_graph_mentions WHERE id=?`, c.After.MentionID).Scan(&recordID); err != nil {
			return err
		}
		records = append(records, recordID)
	}
	if err := e.evidence(d.Provenance, "entity_decision", d.ID, records...); err != nil {
		return err
	}
	e.changed("entity_decision", d.ID, nil, e.visibility(records...))
	return nil
}

func (e *sqliteGraphExecutor) putWork(w GraphWork) error {
	var body string
	err := e.row(`SELECT payload_json FROM memory_graph_work WHERE kind=? AND work_key=?`, w.Kind, w.Key).Scan(&body)
	switch {
	case err == nil:
		if body != string(w.Payload) {
			return ErrGraphConflict
		}
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if err := e.insert(`INSERT INTO memory_graph_work(kind,work_key,payload_json,due_at) VALUES(?,?,?,?)`, w.Kind, w.Key, string(w.Payload), w.DueAt.UnixMilli()); err != nil {
		return err
	}
	e.changed("work", w.Key, nil, nil)
	return nil
}
