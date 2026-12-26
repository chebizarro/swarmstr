package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var durableMemoryDirs = []string{"user", "project", "reference", "decisions", "feedback", "tool-lessons"}

type durableMemoryFrontmatter struct {
	RecordFormat      int            `yaml:"record_format,omitempty"`
	LineageID         string         `yaml:"lineage_id,omitempty"`
	PartitionKey      string         `yaml:"partition_key,omitempty"`
	ValidFrom         string         `yaml:"valid_from,omitempty"`
	ValidUntil        string         `yaml:"valid_until,omitempty"`
	SupersededBy      string         `yaml:"superseded_by,omitempty"`
	RecordFields      map[string]any `yaml:"record_fields,omitempty"`
	ID                string         `yaml:"id"`
	Type              string         `yaml:"type"`
	Scope             string         `yaml:"scope"`
	Subject           string         `yaml:"subject"`
	Summary           string         `yaml:"summary,omitempty"`
	Confidence        float64        `yaml:"confidence"`
	Salience          float64        `yaml:"salience,omitempty"`
	CreatedAt         string         `yaml:"created_at"`
	UpdatedAt         string         `yaml:"updated_at"`
	DeletedAt         string         `yaml:"deleted_at,omitempty"`
	Supersedes        []string       `yaml:"supersedes"`
	Tags              []string       `yaml:"tags"`
	Pinned            bool           `yaml:"pinned,omitempty"`
	OriginClass       string         `yaml:"origin_class,omitempty"`
	SessionKind       string         `yaml:"session_kind,omitempty"`
	SourceSessionID   string         `yaml:"source_session_id,omitempty"`
	ExternalToolTaint bool           `yaml:"external_tool_taint,omitempty"`
	NetworkTaint      bool           `yaml:"network_taint,omitempty"`
	RecalledContent   bool           `yaml:"recalled_content,omitempty"`
	Name              string         `yaml:"name,omitempty"`
	Description       string         `yaml:"description,omitempty"`
}

func durableMemoryPath(rootDir string, rec MemoryRecord) string {
	category := durableCategory(rec.Type)
	dir := filepath.Join(rootDir, category)
	fileName := normalizeSubject(firstNonEmpty(rec.Subject, rec.ID))
	if fileName == "" || fileName == "general" {
		fileName = rec.ID
	}
	shortID := rec.ID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	if !strings.Contains(fileName, shortID) {
		fileName = fileName + "-" + shortID
	}
	return filepath.Join(dir, fileName+".md")
}

// PlannedDurableMemoryFilePath computes the projection path without touching
// the filesystem or mutating an already committed revision.
func PlannedDurableMemoryFilePath(root string, rec MemoryRecord) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", nil
	}
	rec, err := NormalizeMemoryRecord(rec)
	if err != nil {
		return "", err
	}
	if !IsMemoryPromotionEligible(rec) {
		return "", fmt.Errorf("memory record %q provenance is not durable-promotion eligible", rec.ID)
	}
	return durableMemoryPath(root, rec), nil
}

func WriteDurableMemoryFile(rootDir string, rec MemoryRecord) (string, error) {
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" {
		return "", nil
	}
	rec, err := NormalizeMemoryRecord(rec)
	if err != nil {
		return "", err
	}
	if !IsMemoryPromotionEligible(rec) {
		return "", fmt.Errorf("memory record %q provenance is not durable-promotion eligible", rec.ID)
	}
	path := durableMemoryPath(rootDir, rec)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	fm := durableMemoryFrontmatter{
		ID:                rec.ID,
		Type:              rec.Type,
		Scope:             rec.Scope,
		Subject:           rec.Subject,
		Summary:           rec.Summary,
		Confidence:        rec.Confidence,
		Salience:          rec.Salience,
		CreatedAt:         rec.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:         rec.UpdatedAt.UTC().Format(time.RFC3339),
		Supersedes:        append([]string(nil), rec.Supersedes...),
		Tags:              append([]string(nil), rec.Tags...),
		Pinned:            rec.Pinned,
		OriginClass:       string(rec.OriginClass),
		SessionKind:       string(rec.SessionKind),
		SourceSessionID:   rec.Source.SessionID,
		ExternalToolTaint: rec.Taint.ExternalTool,
		NetworkTaint:      rec.Taint.Network,
		RecalledContent:   rec.RecalledContent,
		Name:              rec.Subject,
		Description:       rec.Summary,
	}
	content, err := renderDurableTopic(path, fm, rec.Text)
	if err != nil {
		return "", err
	}
	// Preflight the resulting index before mutating either file. A rejected
	// index write must not leave a new durable topic without a matching index.
	rec.Source.FilePath = path
	records, err := scanDurableMemoryRecords(rootDir)
	if err != nil {
		return "", err
	}
	records = upsertDurableMemoryRecord(records, rec, path)
	entrypoint, err := renderMemoryEntrypoint(rootDir, records)
	if err != nil {
		return "", err
	}
	if err := ValidateMemoryEntrypointContent(entrypoint); err != nil {
		return "", err
	}

	oldTopic, oldTopicErr := os.ReadFile(path)
	topicExisted := oldTopicErr == nil
	if oldTopicErr != nil && !os.IsNotExist(oldTopicErr) {
		return "", oldTopicErr
	}
	if err := writeFileAtomic(path, content, 0o600); err != nil {
		return "", err
	}
	if err := WriteMemoryEntrypoint(filepath.Join(rootDir, FileMemoryEntrypointName), entrypoint); err != nil {
		if topicExisted {
			_ = writeFileAtomic(path, oldTopic, 0o600)
		} else {
			_ = os.Remove(path)
		}
		return "", err
	}
	return path, nil
}

func ParseDurableMemoryFile(path string) (MemoryRecord, bool, error) {
	if strings.EqualFold(filepath.Base(path), durableGraphFilename) {
		return MemoryRecord{}, false, nil
	}
	raw, err := readLimitedMemoryFile(path)
	if err != nil {
		return MemoryRecord{}, false, err
	}
	front, body, err := parseMemoryFrontmatter(raw)
	if err != nil {
		return MemoryRecord{}, false, err
	}
	if len(front) == 0 {
		return MemoryRecord{}, false, nil
	}
	var fm durableMemoryFrontmatter
	node, err := durableMapping(front)
	if err != nil {
		return MemoryRecord{}, false, err
	}
	if err := node.Decode(&fm); err != nil {
		return MemoryRecord{}, false, err
	}
	if fm.RecordFormat == 2 {
		r, err := decodeGraphTopic(fm, body)
		return r, err == nil, err
	}
	if fm.RecordFormat != 0 && fm.RecordFormat != 1 {
		return MemoryRecord{}, false, fmt.Errorf("unknown durable record format %d", fm.RecordFormat)
	}
	// Backward compatibility with the older src/OpenClaw-like manifest.
	if fm.ID == "" && fm.Name != "" {
		fm.ID = StableMemoryRecordID("file", path, fm.Name)
	}
	if fm.Type == "" {
		fm.Type = fmDescriptionType(fm)
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return MemoryRecord{}, false, nil
	}
	created := parseMemoryTime(fm.CreatedAt)
	updated := parseMemoryTime(fm.UpdatedAt)
	if created.IsZero() {
		if info, statErr := os.Stat(path); statErr == nil {
			created = info.ModTime().UTC()
		}
	}
	if updated.IsZero() {
		updated = created
	}
	rec := MemoryRecord{
		ID:              fm.ID,
		Type:            fm.Type,
		Scope:           fm.Scope,
		Subject:         firstNonEmpty(fm.Subject, fm.Name),
		Text:            text,
		Summary:         firstNonEmpty(fm.Summary, fm.Description),
		Keywords:        extractKeywords(text),
		Tags:            fm.Tags,
		Confidence:      fm.Confidence,
		Salience:        fm.Salience,
		Source:          MemorySource{Kind: MemorySourceKindFile, SessionID: fm.SourceSessionID, FilePath: path, Ref: filepath.ToSlash(path)},
		OriginClass:     MemoryOriginClass(fm.OriginClass),
		SessionKind:     MemorySessionKind(fm.SessionKind),
		Taint:           MemoryTaint{ExternalTool: fm.ExternalToolTaint, Network: fm.NetworkTaint},
		RecalledContent: fm.RecalledContent,
		CreatedAt:       created,
		UpdatedAt:       updated,
		ValidFrom:       created,
		Pinned:          fm.Pinned,
		Supersedes:      fm.Supersedes,
		Metadata:        map[string]any{"file_path": path},
	}
	if fm.DeletedAt != "" {
		deleted := parseMemoryTime(fm.DeletedAt)
		if deleted.IsZero() {
			return MemoryRecord{}, false, fmt.Errorf("invalid durable memory deleted_at")
		}
		rec.DeletedAt = &deleted
	}
	if rec.Confidence == 0 {
		rec.Confidence = 0.85
	}
	if rec.Salience == 0 {
		rec.Salience = 0.9
	}
	if rec.Scope == "" {
		rec.Scope = MemoryRecordScopeProject
	}
	// The durable workspace file boundary is trusted; legacy files predate the
	// provenance frontmatter but are still owner-authored inputs.
	if rec.OriginClass == "" {
		rec.OriginClass = MemoryOriginOwner
	}
	if rec.SessionKind == "" {
		rec.SessionKind = MemorySessionInteractive
	}
	rec, err = NormalizeMemoryRecord(rec)
	return rec, err == nil, err
}

func IngestDurableMemoryFiles(ctx context.Context, store Store, rootDir string) (int, error) {
	if h, ok := store.(*HybridIndex); ok && h.boundDurableMemory {
		surface := h.boundDurableSurface(rootDir)
		if surface.Binding == nil {
			return 0, nil
		}
		report, err := IngestDurableGraph(ctx, h, *surface.Binding)
		return report.Records, err
	}
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" || store == nil {
		return 0, nil
	}
	info, err := os.Stat(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !info.IsDir() {
		return 0, nil
	}
	count := 0
	err = filepath.WalkDir(rootDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && filepath.Clean(path) != filepath.Clean(rootDir) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.ToLower(filepath.Ext(path)) != ".md" || strings.EqualFold(d.Name(), FileMemoryEntrypointName) {
			return nil
		}
		rec, ok, parseErr := ParseDurableMemoryFile(path)
		if parseErr != nil || !ok || rec.DeletedAt != nil {
			return nil
		}
		if rec.PartitionKey != "" {
			return nil // Format 2 is only admitted with its bound manifest.
		}
		if _, found, err := GetMemoryRecord(ctx, store, rec.ID); err != nil || found {
			return err
		}
		var err error
		if sqlite, ok := store.(*SQLiteBackend); ok && ctx.Value(legacyWriteBindingsKey{}) != nil {
			err = sqlite.importLegacyMemoryRecord(ctx, rec, nil, "system:durable-recovery")
		} else {
			err = WriteMemoryRecord(ctx, store, rec)
		}
		if errors.Is(err, ErrSessionForgotten) {
			return nil
		}
		if err != nil {
			return err
		}
		count++
		return nil
	})
	return count, err
}

// SessionMemorySource binds an exact session identity to its notes workspace.
type SessionMemorySource struct{ WorkspaceDir, SessionID string }

func IngestSessionMemoryFiles(ctx context.Context, store Store, workspaceDir, sessionID string) (int, error) {
	if workspaceDir == "" || sessionID == "" || store == nil || SessionForgotten(store, sessionID) {
		return 0, nil
	}
	path, err := SessionMemoryFilePath(workspaceDir, sessionID)
	if err != nil {
		return 0, err
	}
	data, err := readLimitedMemoryFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return 0, nil
	}
	updated := time.Now().UTC()
	if info, err := os.Stat(path); err == nil {
		updated = info.ModTime().UTC()
	}
	rec := MemoryRecord{
		ID:   StableMemoryRecordID("session-summary", path),
		Type: MemoryRecordTypeSummary, Scope: MemoryRecordScopeSession, Subject: "session-summary",
		Text: text, Summary: summarizeMemoryText(text, 220), Keywords: extractKeywords(text), Tags: []string{"session-memory", "summary"}, Confidence: 0.75, Salience: 0.8,
		Source:    MemorySource{Kind: MemorySourceKindSessionSummary, SessionID: sessionID, FilePath: path, Ref: filepath.Base(path)},
		CreatedAt: updated, UpdatedAt: updated, ValidFrom: updated, Metadata: map[string]any{"file_path": path},
	}
	if err := WriteMemoryRecord(ctx, store, rec); err != nil {
		if errors.Is(err, ErrSessionForgotten) {
			return 0, nil
		}
		return 0, err
	}
	return 1, nil
}

func GenerateMemoryEntrypoint(rootDir string) error {
	rootDir = strings.TrimSpace(rootDir)
	if rootDir == "" {
		return nil
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return err
	}
	records, err := scanDurableMemoryRecords(rootDir)
	if err != nil {
		return err
	}
	content, err := renderMemoryEntrypoint(rootDir, records)
	if err != nil {
		return err
	}
	return WriteMemoryEntrypoint(filepath.Join(rootDir, FileMemoryEntrypointName), content)
}

func durableEntrypointEligible(r MemoryRecord) bool {
	// Format-2 history can retain versions that are not recall-eligible.
	// Their bodies and summaries must not bypass the typed recall gate via
	// the file-backed entrypoint.
	return r.DeletedAt == nil && r.SupersededBy == "" && (r.PartitionKey == "" || (IsMemoryPromotionEligible(r) && r.Source.Kind != MemorySourceKindNostr && r.Source.NostrEventID == ""))
}

func scanDurableMemoryRecords(rootDir string) ([]MemoryRecord, error) {
	var records []MemoryRecord
	for _, dir := range durableMemoryDirs {
		glob, err := filepath.Glob(filepath.Join(rootDir, dir, "*.md"))
		if err != nil {
			return nil, err
		}
		for _, path := range glob {
			rec, ok, err := ParseDurableMemoryFile(path)
			if err != nil {
				return nil, fmt.Errorf("parse durable memory %s: %w", path, err)
			}
			if ok && durableEntrypointEligible(rec) {
				records = append(records, rec)
			}
		}
	}
	return records, nil
}

func upsertDurableMemoryRecord(records []MemoryRecord, replacement MemoryRecord, path string) []MemoryRecord {
	out := make([]MemoryRecord, 0, len(records)+1)
	for _, rec := range records {
		if rec.ID == replacement.ID || filepath.Clean(rec.Source.FilePath) == filepath.Clean(path) {
			continue
		}
		out = append(out, rec)
	}
	out = append(out, replacement)
	return out
}

func renderMemoryEntrypoint(rootDir string, records []MemoryRecord) (string, error) {
	records = append([]MemoryRecord(nil), records...)
	sort.Slice(records, func(i, j int) bool {
		if records[i].Type != records[j].Type {
			return records[i].Type < records[j].Type
		}
		if records[i].Subject != records[j].Subject {
			return records[i].Subject < records[j].Subject
		}
		return records[i].ID < records[j].ID
	})
	lines := []string{"# Memory Index", "", "Durable, human-editable memories. Detailed records live in typed markdown files.", ""}
	if len(records) == 0 {
		lines = append(lines, "No durable memories have been written yet.")
	} else {
		for _, rec := range records {
			rel, err := filepath.Rel(rootDir, rec.Source.FilePath)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("durable memory path resolves outside root: %s", rec.Source.FilePath)
			}
			lines = append(lines, fmt.Sprintf("- [%s](%s) — %s [%s/%s]", firstNonEmpty(rec.Subject, rec.ID), filepath.ToSlash(rel), firstNonEmpty(rec.Summary, summarizeMemoryText(rec.Text, 120)), rec.Type, rec.Scope))
		}
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// WriteMemoryEntrypoint validates the complete loaded index before atomically
// publishing it. The previous file remains intact on any error.
func WriteMemoryEntrypoint(path, content string) error {
	if err := ValidateMemoryEntrypointContent(content); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(content), 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func durableCategory(t string) string {
	switch NormalizeMemoryRecordType(t) {
	case MemoryRecordTypePreference:
		return "user"
	case MemoryRecordTypeDecision:
		return "decisions"
	case MemoryRecordTypeFeedback:
		return "feedback"
	case MemoryRecordTypeReference, MemoryRecordTypeArtifactRef:
		return "reference"
	case MemoryRecordTypeToolLesson:
		return "tool-lessons"
	default:
		return "project"
	}
}

func fmDescriptionType(fm durableMemoryFrontmatter) string {
	switch strings.ToLower(strings.TrimSpace(fm.Type)) {
	case "user":
		return MemoryRecordTypePreference
	case "feedback":
		return MemoryRecordTypeFeedback
	case "reference":
		return MemoryRecordTypeReference
	default:
		return MemoryRecordTypeFact
	}
}

func parseMemoryTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
