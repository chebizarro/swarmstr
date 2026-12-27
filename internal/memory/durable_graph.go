package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// DurableRootBinding is supplied by the daemon, never decoded from a topic or
// manifest. AgentID is exact for an agent root; the partition owns visibility.
type DurableRootBinding struct{ RootDir, PartitionKey, AgentID string }

func (b DurableRootBinding) validate() error {
	if !filepath.IsAbs(b.RootDir) || !validGraphPartition(b.PartitionKey) || b.PartitionKey == QuarantinePartitionKey {
		return fmt.Errorf("invalid durable root binding")
	}
	parts := diskPartitionParts(b.PartitionKey)
	if parts[0] == MemoryRecordScopeAgent && b.AgentID != parts[2] {
		return fmt.Errorf("agent root has no matching configured agent")
	}
	return nil
}

const durableManifestLimit = 32 << 20

// No record bodies, execution queues, or sync state are stored in the manifest.
type durableManifest struct {
	GraphFormat     int                           `json:"graph_format"`
	PartitionKey    string                        `json:"partition_key"`
	Versions        map[string]string             `json:"versions"`
	VersionLineages map[string]string             `json:"version_lineages"`
	Lineages        map[string]MemoryLineage      `json:"lineages"`
	Links           map[string]MemoryLink         `json:"links"`
	LinkRevisions   map[string]MemoryLinkRevision `json:"link_revisions"`
	Entities        map[string]MemoryEntity       `json:"entities"`
	Mentions        map[string]MemoryMention      `json:"mentions"`
	Assignments     map[string]MentionAssignment  `json:"assignments"`
	Decisions       map[string]EntityDecision     `json:"decisions"`
	Evidence        []jsonGraphEvidence           `json:"evidence"`
	Denials         []jsonGraphDenial             `json:"denials"`
}

type DurableGraphReport struct{ Records, Omitted, Rejected, Downgraded, Conflicts int }

func durableManifestFrom(s *jsonGraphSnapshot, part string) durableManifest {
	denials := []jsonGraphDenial{}
	for _, d := range s.ScopedDenials {
		if d.PartitionKey == part {
			denials = append(denials, d.jsonGraphDenial)
		}
	}
	sort.Slice(denials, func(i, j int) bool {
		a, b := denials[i], denials[j]
		return a.Kind < b.Kind || a.Kind == b.Kind && a.ID < b.ID
	})
	return durableManifest{GraphFormat: 1, PartitionKey: part, Versions: map[string]string{}, VersionLineages: map[string]string{}, Lineages: s.Lineages, Links: s.Links, LinkRevisions: s.LinkRevisions, Entities: s.Entities, Mentions: s.Mentions, Assignments: s.Assignments, Decisions: s.Decisions, Evidence: s.Evidence, Denials: denials}
}

func (m durableManifest) snapshot() *jsonGraphSnapshot {
	s := newJSONGraphSnapshot()
	s.Lineages, s.Links, s.LinkRevisions, s.Entities, s.Mentions, s.Assignments, s.Decisions, s.Evidence = m.Lineages, m.Links, m.LinkRevisions, m.Entities, m.Mentions, m.Assignments, m.Decisions, m.Evidence
	for _, d := range m.Denials {
		s.ScopedDenials = append(s.ScopedDenials, scopedGraphDenial{m.PartitionKey, d})
	}
	return s
}

func durableDigest(r MemoryRecord) (string, error) {
	f, err := graphTopic(r, MemoryLineage{}) // Pin state belongs to the manifest, not a version.
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	return contentHash(string(raw) + "\n" + strings.TrimSpace(r.Text)), nil
}

// Prune until closed. Availability of one object can depend on another that
// was removed on the previous pass (e.g. a decision and its assignments).
func closeDurableGraph(s *jsonGraphSnapshot, part string) int {
	removed := 0
	before := func() int {
		return len(s.Records) + len(s.Lineages) + len(s.Links) + len(s.LinkRevisions) + len(s.Entities) + len(s.Mentions) + len(s.Assignments) + len(s.Decisions)
	}
	for {
		n := before()
		record := func(id string) bool { return id == "" || s.Records[id].ID != "" }
		has := func(p GraphProvenance) bool {
			for _, e := range p.Evidence {
				if !record(e.RecordID) {
					return false
				}
			}
			return true
		}
		for id, r := range s.Records {
			ok := r.PartitionKey == part && s.Lineages[r.LineageID].ID != "" && record(r.SupersededBy)
			for _, dep := range r.Supersedes {
				ok = ok && record(dep)
			}
			for _, dep := range recordMetadataEvidence(r.Metadata) {
				ok = ok && record(dep)
			}
			if !ok {
				delete(s.Records, id)
			}
		}
		for id, l := range s.Lineages {
			if l.PartitionKey != part || !record(l.HeadRecordID) || (l.HeadRecordID == "" && l.RetiredAt == nil) {
				delete(s.Lineages, id)
			}
		}
		for id, v := range s.Links {
			if v.PartitionKey != part || s.Lineages[v.SrcLineageID].ID == "" || s.Lineages[v.DstLineageID].ID == "" || s.LinkRevisions[v.HeadRevisionID].RevisionID == "" {
				delete(s.Links, id)
			}
		}
		for id, v := range s.LinkRevisions {
			if s.Links[v.LinkID].LinkID == "" || !has(v.Provenance) || (v.PreviousRevisionID != "" && s.LinkRevisions[v.PreviousRevisionID].RevisionID == "") {
				delete(s.LinkRevisions, id)
			}
		}
		for id, v := range s.Entities {
			if v.PartitionKey != part || !has(v.Provenance) {
				delete(s.Entities, id)
			}
		}
		for id, v := range s.Mentions {
			if !record(v.RecordID) || !has(v.Provenance) || (v.HeadAssignmentID != "" && s.Assignments[v.HeadAssignmentID].RevisionID == "") {
				delete(s.Mentions, id)
			}
		}
		for id, v := range s.Assignments {
			if s.Mentions[v.MentionID].ID == "" || !has(v.Provenance) || (v.EntityID != "" && s.Entities[v.EntityID].ID == "") || (v.DecisionID != "" && s.Decisions[v.DecisionID].ID == "") {
				delete(s.Assignments, id)
			}
		}
		for id, v := range s.Decisions {
			ok := v.PartitionKey == part && has(v.Provenance) && (v.InverseOf == "" || s.Decisions[v.InverseOf].ID != "")
			for _, c := range v.Changes {
				ok = ok && s.Assignments[c.After.RevisionID].RevisionID != "" && (c.Before.RevisionID == "" || s.Assignments[c.Before.RevisionID].RevisionID != "")
			}
			if !ok {
				delete(s.Decisions, id)
			}
		}
		delta := n - before()
		removed += delta
		if delta == 0 {
			break
		}
	}
	evidence := make([]jsonGraphEvidence, 0, len(s.Evidence))
	for _, e := range s.Evidence {
		var ok bool
		switch e.ObjectKind {
		case "link":
			_, ok = s.LinkRevisions[e.RevisionID]
		case "entity":
			_, ok = s.Entities[e.RevisionID]
		case "mention":
			_, ok = s.Mentions[e.RevisionID]
		case "assignment":
			_, ok = s.Assignments[e.RevisionID]
		case "entity_decision":
			_, ok = s.Decisions[e.RevisionID]
		}
		if ok {
			evidence = append(evidence, e)
		}
	}
	s.Evidence = evidence
	return removed
}

func recordMetadataEvidence(md map[string]any) []string {
	var out []string
	for _, k := range []string{"reflection_source_ids", "promotion_source_ids"} {
		switch list := md[k].(type) {
		case []string:
			out = append(out, list...)
		case []any:
			for _, v := range list {
				if id, ok := v.(string); ok {
					out = append(out, id)
				}
			}
		}
	}
	return out
}

// Only one-level managed topics are part of a root, not nested roots or
// symlinks. This is also how the entrypoint discovers managed topics.
func graphTopics(b DurableRootBinding) (map[string]string, error) {
	if resolved, err := canonicalDurableRoot(b.RootDir); err != nil {
		return nil, err
	} else if resolved != b.RootDir {
		return nil, fmt.Errorf("durable root changed identity")
	}
	paths := map[string]string{}
	for _, cat := range durableMemoryDirs {
		dir := filepath.Join(b.RootDir, cat)
		if i, e := os.Lstat(dir); e == nil && !i.IsDir() {
			return nil, fmt.Errorf("invalid durable topic directory %s", dir)
		}
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") || strings.EqualFold(e.Name(), durableGraphFilename) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			r, ok, err := ParseDurableMemoryFile(path)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if !ok {
				continue
			}
			if paths[r.ID] != "" {
				return nil, fmt.Errorf("duplicate durable version %q", r.ID)
			}
			paths[r.ID] = path
		}
	}
	return paths, nil
}

func exportDurableGraph(ctx context.Context, b DurableRootBinding, state *jsonGraphSnapshot) (DurableGraphReport, error) {
	var report DurableGraphReport
	if err := b.validate(); err != nil {
		return report, err
	}
	fileMemorySnapshotMu.Lock()
	defer fileMemorySnapshotMu.Unlock()
	paths, err := graphTopics(b)
	if err != nil {
		return report, err
	}
	s := state.copy()
	durable := map[string]bool{}
	for id, r := range s.Records {
		if r.PartitionKey == b.PartitionKey && (paths[id] != "" || hasDurableMetadata(r) || (r.Source.FilePath != "" && filepath.Ext(r.Source.FilePath) == ".md" && filepath.Base(filepath.Dir(r.Source.FilePath)) == durableCategory(r.Type))) {
			durable[r.LineageID] = true
		}
	}
	for id, r := range s.Records {
		if r.PartitionKey != b.PartitionKey || !durable[r.LineageID] {
			delete(s.Records, id)
		}
	}
	for id, l := range s.Lineages {
		if !durable[id] && !(l.PartitionKey == b.PartitionKey && l.RetiredAt != nil && l.HeadRecordID == "") {
			delete(s.Lineages, id)
		}
	}
	report.Omitted = closeDurableGraph(s, b.PartitionKey)
	manifestPath := filepath.Join(b.RootDir, durableGraphFilename)
	if len(paths) == 0 && len(s.Records) == 0 && len(s.Lineages) == 0 {
		if _, err := os.Lstat(manifestPath); os.IsNotExist(err) {
			return report, nil
		} else if err != nil {
			return report, err
		}
	}
	prior, err := readDurableManifest(manifestPath)
	if err != nil && !os.IsNotExist(err) {
		return report, err
	}
	if err == nil && prior.PartitionKey != b.PartitionKey {
		return report, fmt.Errorf("durable manifest partition does not match its root")
	}
	for id := range prior.Versions {
		if state.Records[id].ID == "" && !state.denials[[2]string{"record", id}] && !state.scopedDenied[[3]string{b.PartitionKey, "record", id}] {
			report.Conflicts++
			return report, fmt.Errorf("durable version %q awaits recovery; retaining the manifest", id)
		}
	}
	m := durableManifestFrom(s, b.PartitionKey)
	type topic struct {
		path string
		data []byte
	}
	files := make([]topic, 0, len(s.Records))
	var index []MemoryRecord
	for id, r := range s.Records {
		l := s.Lineages[r.LineageID]
		m.VersionLineages[id] = r.LineageID
		m.Versions[id], err = durableDigest(r)
		if err != nil {
			return report, err
		}
		path := paths[id]
		if path == "" {
			path = graphTopicPath(b.RootDir, r)
		} else {
			previous, _, err := ParseDurableMemoryFile(path)
			if err != nil {
				return report, err
			}
			if previous.PartitionKey != "" && previous.PartitionKey != b.PartitionKey {
				return report, fmt.Errorf("durable topic claims a different partition: %s", path)
			}
			if previous.PartitionKey != "" && r.DeletedAt == nil {
				digest, err := durableDigest(previous)
				if err != nil {
					return report, err
				}
				next := s.Records[r.SupersededBy]
				applied := next.ID != "" && next.Text == previous.Text && next.Subject == previous.Subject && next.Confidence == previous.Confidence && slices.Equal(next.Tags, previous.Tags) && next.Summary == previous.Summary
				if digest != m.Versions[id] && digest != prior.Versions[id] && !applied {
					report.Conflicts++
					return report, fmt.Errorf("durable topic %q has an unapplied edit", id)
				}
			}
			if l.HeadRecordID != id {
				l.Pinned = previous.Pinned
			}
		}
		f, err := graphTopic(r, l)
		if err != nil {
			return report, err
		}
		data, err := renderDurableTopic(path, f, r.Text)
		if err != nil {
			return report, err
		}
		files = append(files, topic{path, data})
		if l.HeadRecordID == id && l.RetiredAt == nil && durableEntrypointEligible(r) {
			r.Source.FilePath = path
			index = append(index, r)
		}
	}
	// Existing legacy-only topics remain in the entrypoint. Format 2 entries
	// not in this authority's live closure never contribute prompt text.
	for id, path := range paths {
		if _, ok := s.Records[id]; ok {
			continue
		}
		r, ok, err := ParseDurableMemoryFile(path)
		if err != nil {
			return report, err
		}
		if ok && r.PartitionKey == "" && r.DeletedAt == nil && r.SupersededBy == "" && !state.denials[[2]string{"record", id}] && !state.forgotten[r.Source.SessionID] {
			index = append(index, r)
		}
	}
	entry, err := renderMemoryEntrypoint(b.RootDir, index)
	if err != nil {
		return report, err
	}
	if err = ValidateMemoryEntrypointContent(entry); err != nil {
		return report, err
	}
	sort.Slice(m.Evidence, func(i, j int) bool {
		a, z := m.Evidence[i], m.Evidence[j]
		return a.ObjectKind < z.ObjectKind || a.ObjectKind == z.ObjectKind && (a.RevisionID < z.RevisionID || a.RevisionID == z.RevisionID && (a.RecordID < z.RecordID || a.RecordID == z.RecordID && a.Role < z.Role))
	})
	raw, err := encodeDurableManifest(m)
	if err != nil {
		return report, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	for _, file := range files {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		if err = writeDurableIfChanged(file.path, file.data); err != nil {
			return report, err
		}
	}
	if err = writeDurableGraphEntrypoint(b.RootDir, entry); err != nil {
		return report, err
	}
	if err = writeDurableIfChanged(manifestPath, raw); err != nil {
		return report, err
	}
	report.Records = len(s.Records)
	return report, nil
}

func encodeDurableManifest(m durableManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(raw) > durableManifestLimit {
		return nil, fmt.Errorf("durable manifest exceeds size limit")
	}
	return append(append([]byte("---\n"), raw...), []byte("\n---\n")...), nil
}

// Hard erasure owns a synchronous manifest projection. Preserve unrelated
// versions (including ones whose topics are temporarily absent), while
// dropping any assertion whose dependencies were erased.
func eraseDurableManifestVersions(root string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	path := filepath.Join(root, durableGraphFilename)
	m, err := readDurableManifest(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	s := m.snapshot()
	when := graphTime(time.Now())
	changed := false
	for id, lineage := range m.VersionLineages {
		s.Records[id] = MemoryRecord{ID: id, LineageID: lineage, PartitionKey: m.PartitionKey}
	}
	add := func(kind, id string) {
		if !slices.ContainsFunc(s.ScopedDenials, func(d scopedGraphDenial) bool { return d.Kind == kind && d.ID == id }) {
			s.ScopedDenials = append(s.ScopedDenials, scopedGraphDenial{m.PartitionKey, jsonGraphDenial{kind, id, when}})
		}
	}
	for _, id := range ids {
		if m.Versions[id] == "" {
			continue
		}
		changed = true
		delete(s.Records, id)
		add("record", id)
		l := s.Lineages[m.VersionLineages[id]]
		if l.HeadRecordID == id {
			l.HeadRecordID = ""
			l.RetiredAt = &when
			l.Pinned, l.PinnedAt, l.PinnedBy = false, nil, ""
			s.Lineages[l.ID] = l
			add("lineage", l.ID)
		}
	}
	if !changed {
		return nil
	}
	linkIDs := make([]string, 0, len(s.Links))
	for id := range s.Links {
		linkIDs = append(linkIDs, id)
	}
	_ = closeDurableGraph(s, m.PartitionKey)
	for _, id := range linkIDs {
		if s.Links[id].LinkID == "" {
			add("assertion", id)
		}
	}
	next := durableManifestFrom(s, m.PartitionKey)
	for id := range s.Records {
		next.Versions[id] = m.Versions[id]
		next.VersionLineages[id] = m.VersionLineages[id]
	}
	data, err := encodeDurableManifest(next)
	if err != nil {
		return err
	}
	return writeDurableIfChanged(path, data)
}

func writeDurableGraphEntrypoint(root, entry string) error {
	path := filepath.Join(root, FileMemoryEntrypointName)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("not a regular durable entrypoint: %s", path)
		}
		raw, err := readLimitedMemoryFile(path)
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(raw, []byte("# Memory Index\n\nDurable, human-editable memories.")) {
			return nil
		} // Leave a hand-authored workspace entrypoint alone.
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeDurableIfChanged(path, []byte(entry))
}

func writeDurableIfChanged(path string, data []byte) error {
	i, err := os.Lstat(path)
	if err == nil {
		if !i.Mode().IsRegular() {
			return fmt.Errorf("not a regular durable file: %s", path)
		}
		if i.Size() == int64(len(data)) {
			old, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Equal(old, data) {
				return nil
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeFileAtomic(path, data, 0o600)
}

func readDurableManifest(path string) (durableManifest, error) {
	var m durableManifest
	info, err := os.Lstat(path)
	if err != nil {
		return m, err
	}
	if !info.Mode().IsRegular() {
		return m, fmt.Errorf("not a regular graph manifest")
	}
	f, err := os.Open(path)
	if err != nil {
		return m, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, durableManifestLimit+64))
	if err != nil {
		return m, err
	}
	if len(raw) >= durableManifestLimit+64 {
		return m, fmt.Errorf("durable manifest exceeds size limit")
	}
	front, _, err := parseMemoryFrontmatter(raw)
	if err != nil {
		return m, err
	}
	if err = rejectDuplicateGraphKeys(json.NewDecoder(bytes.NewReader(front))); err != nil {
		return m, err
	}
	err = json.Unmarshal(front, &m)
	if err == nil && m.GraphFormat != 1 {
		err = fmt.Errorf("unsupported durable graph format %d", m.GraphFormat)
	}
	if err == nil && (m.Versions == nil || m.VersionLineages == nil || m.Lineages == nil || m.Links == nil || m.LinkRevisions == nil || m.Entities == nil || m.Mentions == nil || m.Assignments == nil || m.Decisions == nil) {
		err = fmt.Errorf("durable graph manifest missing required collections")
	}
	return m, err
}

func loadDurableGraph(b DurableRootBinding) (*jsonGraphSnapshot, DurableGraphReport, error) {
	var report DurableGraphReport
	if err := b.validate(); err != nil {
		return nil, report, err
	}
	fileMemorySnapshotMu.Lock()
	defer fileMemorySnapshotMu.Unlock()
	paths, err := graphTopics(b)
	if err != nil {
		return nil, report, err
	}
	m, err := readDurableManifest(filepath.Join(b.RootDir, durableGraphFilename))
	if errors.Is(err, os.ErrNotExist) {
		m, err = durableManifestFrom(newJSONGraphSnapshot(), b.PartitionKey), nil
	}
	if err != nil {
		return nil, report, err
	}
	if m.PartitionKey != b.PartitionKey {
		report.Rejected++
		return nil, report, fmt.Errorf("durable manifest partition does not match its root")
	}
	s := m.snapshot()
	for id, hash := range m.Versions {
		path := paths[id]
		if path == "" {
			report.Omitted++
			continue
		}
		r, ok, err := ParseDurableMemoryFile(path)
		if err != nil {
			return nil, report, err
		}
		if !ok || r.PartitionKey != b.PartitionKey || r.LineageID != m.VersionLineages[id] || (b.AgentID != "" && r.AgentID != "" && r.AgentID != b.AgentID) {
			report.Rejected++
			continue
		}
		got, err := durableDigest(r)
		if err != nil {
			return nil, report, err
		}
		if got != hash {
			report.Conflicts++
			continue
		}
		r.Source.FilePath = path
		if b.AgentID != "" {
			r.AgentID = b.AgentID
		}
		if r.Source.Kind == MemorySourceKindNostr || r.Source.NostrEventID != "" || (r.OriginClass != "" && !IsMemoryOriginClassValid(r.OriginClass)) {
			r.OriginClass = MemoryOriginDurableImport
			r.Source.NostrEventID = ""
			report.Downgraded++
		}
		r.Metadata["durable_import"] = true // Replication requires an authority-local eligibility decision.
		r.Pinned = false                    // Authority hydrates this from the lineage.
		s.Records[id] = r
	}
	// Legacy topics may seed an identity but may not restore assertions or
	// select a known head. Root binding, not format-1 scope, sets admission.
	part := diskPartitionParts(b.PartitionKey)
	for id, path := range paths {
		if _, inManifest := m.Versions[id]; inManifest {
			continue
		}
		r, ok, err := ParseDurableMemoryFile(path)
		if err != nil {
			return nil, report, err
		}
		if !ok || r.PartitionKey != "" || r.DeletedAt != nil {
			continue
		}
		if r.Scope != part[0] {
			report.Rejected++
			continue
		}
		r.PartitionKey, r.LineageID = b.PartitionKey, r.ID
		r.AgentID = b.AgentID
		r.Source.FilePath = path
		r.Supersedes, r.SupersededBy = nil, ""
		r.Metadata["durable_import"] = true
		s.Lineages[r.LineageID] = MemoryLineage{ID: r.LineageID, PartitionKey: r.PartitionKey, HeadRecordID: r.ID, CreatedAt: r.CreatedAt, Pinned: r.Pinned}
		r.Pinned = false
		s.Records[id] = r
	}
	filterDurableDenials(s)
	report.Omitted += closeDurableGraph(s, b.PartitionKey)
	return s, report, s.validate()
}
