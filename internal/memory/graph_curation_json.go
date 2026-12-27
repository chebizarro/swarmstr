package memory

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
)

func currentCurationHead(s *jsonGraphSnapshot, l MemoryLineage) MemoryRecord {
	r := s.Records[l.HeadRecordID]
	if l.RetiredAt != nil || r.DeletedAt != nil || r.PartitionKey == "" || r.PartitionKey == QuarantinePartitionKey || r.Subject == "" {
		return MemoryRecord{}
	}
	return r
}

func (s *jsonGraphSnapshot) indexCurationSubjects() {
	s.curationSubjects = map[curationSubject][]string{}
	for _, l := range s.Lineages {
		if r := currentCurationHead(s, l); r.ID != "" {
			k := curationSubject{r.PartitionKey, r.Subject}
			s.curationSubjects[k] = append(s.curationSubjects[k], r.ID)
		}
	}
	for _, ids := range s.curationSubjects {
		slices.Sort(ids)
	}
	// The merged wire suppression identity for curation is the symmetric
	// lineage pair, even when the evidence versions change.
	s.curationRemovals = map[[3]string]bool{}
	for _, l := range s.Links {
		if l.Kind == LinkContradicts && l.Producer == curationActor && s.LinkRevisions[l.HeadRevisionID].State == LinkRemoved {
			s.curationRemovals[[3]string{l.PartitionKey, l.SrcLineageID, l.DstLineageID}] = true
		}
	}
}

func enqueueJSONCuration(before, after *jsonGraphSnapshot) bool {
	changed := false
	pending := map[string]bool{}
	for _, w := range after.Work {
		if w.Kind == GraphWorkCuration {
			pending[w.Key] = true
		}
	}
	enqueue := func(r MemoryRecord) {
		if r.ID == "" {
			return
		}
		k := curationSubject{r.PartitionKey, r.Subject}
		key := recordJSON([2]string{k.Partition, k.Subject})
		if pending[key] {
			return
		}
		pending[key] = true
		after.Work = append(after.Work, GraphWork{Kind: GraphWorkCuration, Key: key, Payload: []byte(recordJSON(k)), DueAt: time.UnixMilli(1).UTC()})
		changed = true
	}
	for id, l := range before.Lineages {
		a, b := currentCurationHead(before, l), currentCurationHead(after, after.Lineages[id])
		if a.ID != b.ID || a.Subject != b.Subject || a.PartitionKey != b.PartitionKey || a.Text != b.Text || a.Taint != b.Taint ||
			!a.ValidFrom.Equal(b.ValidFrom) || !sameCurationTime(a.ValidUntil, b.ValidUntil) {
			enqueue(a)
			enqueue(b)
		}
	}
	for id, l := range after.Lineages {
		if _, exists := before.Lineages[id]; !exists {
			enqueue(currentCurationHead(after, l))
		}
	}
	return changed
}

func sameCurationTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (g *JSONGraph) graphCurationDisabled() bool { return g.curationDisabled }

func (g *JSONGraph) curationWakeup() <-chan struct{} { return g.curationWake.Events() }

func (g *JSONGraph) curate(ctx context.Context, now time.Time, pair []string) (bool, int, error) {
	if g.graphCurationDisabled() {
		return false, 0, nil
	}
	g.writer.Lock()
	defer g.writer.Unlock()
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	s := g.current.Load()
	if s == nil || g.lock == nil {
		return false, 0, ErrGraphNotFound
	}
	var subject curationSubject
	work := -1
	ids := pair
	if pair == nil {
		for i, w := range s.Work {
			if w.Kind == GraphWorkCuration && w.Key != curationDiagnosticsKey && (work < 0 || w.Key < s.Work[work].Key) {
				work = i
			}
		}
		if work < 0 {
			return false, 0, nil
		}
		if err := json.Unmarshal(s.Work[work].Payload, &subject); err != nil {
			return false, 0, err
		}
		ids = s.curationSubjects[subject]
	} else {
		r := s.Records[pair[0]]
		subject = curationSubject{r.PartitionKey, r.Subject}
		if subject.Partition == "" || subject.Partition == QuarantinePartitionKey {
			return false, 0, nil
		}
	}
	actor := GraphActor{ID: curationActor, PartitionKey: subject.Partition, Now: now}
	reader := jsonGraphExecutor{s: s, actor: actor}
	var records []MemoryRecord
	for _, id := range ids {
		r, err := reader.record(id, true)
		if err != nil || r.Subject != subject.Subject || s.forgotten[r.Source.SessionID] ||
			s.scopedDenied[[3]string{r.PartitionKey, "record", r.ID}] || s.scopedDenied[[3]string{r.PartitionKey, "lineage", r.LineageID}] ||
			s.scopedDenied[[3]string{r.PartitionKey, "session", r.Source.SessionID}] {
			continue
		}
		records = append(records, r)
		if len(records) > curationRecordLimit {
			break
		}
	}
	if pair != nil && len(records) != 2 {
		return false, 0, nil
	}
	e := jsonGraphExecutor{ctx: ctx, path: g.path, s: s.copy(), actor: actor}
	truncated, dropped, err := runCuration(records, now, func(p PutGraphLink) error {
		id := p.Link.LinkID
		if _, exists := s.Links[id]; exists || s.denials[[2]string{"assertion", id}] || s.scopedDenied[[3]string{subject.Partition, "assertion", id}] ||
			s.curationRemovals[[3]string{subject.Partition, p.Link.SrcLineageID, p.Link.DstLineageID}] {
			return nil
		}
		change, err := normalizeGraphChange(p, actor)
		if err != nil {
			return err
		}
		return e.apply(change, nil)
	})
	if err != nil {
		return false, 0, err
	}
	d, err := s.curationDiagnostics()
	if err != nil {
		return false, 0, err
	}
	d.add(truncated, dropped)
	// Use original indexes until all edits are staged; commit rebuilds them.
	w := GraphWork{Kind: GraphWorkCuration, Key: curationDiagnosticsKey, Payload: []byte(recordJSON(d)), DueAt: time.UnixMilli(1).UTC()}
	if n, ok := s.workKeys[[2]string{string(GraphWorkCuration), curationDiagnosticsKey}]; ok {
		e.s.Work[n] = w
	} else {
		e.s.Work = append(e.s.Work, w)
	}
	if work >= 0 {
		e.s.Work = slices.Delete(e.s.Work, work, work+1)
	}
	if e.s.Generation == math.MaxUint64 {
		return false, 0, errors.New("JSON graph generation exhausted")
	}
	e.s.Generation++
	err = g.commit(ctx, e.s, e.receipt)
	return true, len(e.receipt.Changed), err
}

func (s *jsonGraphSnapshot) curationDiagnostics() (d GraphCurationDiagnostics, err error) {
	if n, ok := s.workKeys[[2]string{string(GraphWorkCuration), curationDiagnosticsKey}]; ok {
		err = json.Unmarshal(s.Work[n].Payload, &d)
	}
	return
}
