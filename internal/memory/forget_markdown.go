package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func forgetMarkdown(ctx context.Context, e forgetEntry) error {
	for _, path := range e.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := removeSessionMemoryFile(path); err != nil {
			return err
		}
	}
	return walkForgetMarkdown(ctx, e.DurableRoots, append(slices.Clone(e.IDs), e.ErasedIDs...), func(path string, rec MemoryRecord) error {
		if slices.Contains(e.IDs, rec.ID) || slices.Contains(e.ErasedIDs, rec.ID) || (rec.Source.SessionID != "" && slices.Contains(e.Aliases, rec.Source.SessionID)) {
			return removeSessionMemoryFile(path)
		}
		return nil
	})
}

// Share the snapshot refresh mutex so neither removal nor the regenerated
// entrypoint can race copying a forgotten topic to another managed surface.
func walkForgetMarkdown(ctx context.Context, roots []string, erased []string, update func(string, MemoryRecord) error) error {
	fileMemorySnapshotMu.Lock()
	defer fileMemorySnapshotMu.Unlock()
	for _, root := range roots {
		resolved, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if resolved != root {
			return errors.New("memory vault is not canonical")
		}
		if err := eraseDurableManifestVersions(root, erased); err != nil {
			return err
		}
		for _, category := range durableMemoryDirs {
			dir := filepath.Join(root, category)
			categoryDir, err := filepath.EvalSymlinks(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if dir != categoryDir {
				return errors.New("memory category is not canonical")
			}
			items, err := os.ReadDir(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			for _, item := range items {
				if err := ctx.Err(); err != nil {
					return err
				}
				if item.IsDir() || (!strings.HasSuffix(item.Name(), ".md") && !strings.HasSuffix(item.Name(), ".md.tombstone")) {
					continue
				}
				if item.Type()&os.ModeSymlink != 0 {
					return errors.New("symlink in managed memory vault")
				}
				path := filepath.Join(dir, item.Name())
				rec, ok, err := ParseDurableMemoryFile(path)
				if err != nil {
					return err
				}
				if ok {
					if err := update(path, rec); err != nil {
						return err
					}
				}
			}
		}
		// Regenerate even on retry after unlink but before entrypoint update.
		records, err := scanDurableMemoryRecords(root)
		if err != nil {
			return err
		}
		entry, err := renderMemoryEntrypoint(root, records)
		if err != nil {
			return err
		}
		if err = ValidateMemoryEntrypointContent(entry); err != nil {
			return err
		}
		if err = writeDurableGraphEntrypoint(root, entry); err != nil {
			return err
		}
	}
	return nil
}

func forgetRecordMarkdown(ctx context.Context, p recordForgetProjection) error {
	roots := slices.Clone(p.Roots)
	if p.Path != "" {
		path := filepath.Clean(p.Path)
		dir := filepath.Dir(path)
		// Source.FilePath may be a transcript. Only scan durable topic roots
		// and only change an exact matching record ID.
		if filepath.IsAbs(path) && slices.Contains(durableMemoryDirs, filepath.Base(dir)) && strings.HasSuffix(path, ".md") {
			roots = append(roots, filepath.Dir(dir))
		}
	}
	slices.Sort(roots)
	var erased []string
	if p.Mode == "local_only" {
		erased = []string{p.ID}
	}
	return walkForgetMarkdown(ctx, slices.Compact(roots), erased, func(path string, rec MemoryRecord) error {
		if rec.ID != p.ID {
			return nil
		}
		if p.Mode == "local_only" {
			return removeSessionMemoryFile(path)
		}
		raw, err := readLimitedMemoryFile(path)
		if err != nil {
			return err
		}
		front, body, err := parseMemoryFrontmatter(raw)
		if err != nil {
			return err
		}
		var fields durableMemoryFrontmatter
		mapping, err := durableMapping(front)
		if err != nil {
			return err
		}
		if err = mapping.Decode(&fields); err != nil {
			return err
		}
		fields.DeletedAt = p.At.UTC().Format(time.RFC3339Nano)
		content, err := renderDurableTopic(path, fields, string(body))
		if err != nil {
			return err
		}
		return writeFileAtomic(path, content, 0600)
	})
}

func managedForgetRoots(base string, roots []string, agent string) []string {
	agent = sanitizeAgentMemoryPathComponent(agent)
	if agent == "" {
		return nil
	}
	out := []string{filepath.Join(resolvedWorkspaceRoot(base), userAgentMemoryDirName, agent)}
	for _, root := range roots {
		if root == "" {
			continue
		}
		root = resolvedWorkspaceRoot(root)
		out = append(out, filepath.Join(root, projectAgentMemoryDirName, agent), filepath.Join(root, localAgentMemoryDirName, agent), projectAgentMemorySnapshotDir(root, agent))
	}
	slices.Sort(out)
	return slices.Compact(out)
}
