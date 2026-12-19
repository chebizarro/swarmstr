package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// The snapshot refresh path uses the same mutex, so it cannot copy a
	// topic between its deletion and index regeneration.
	fileMemorySnapshotMu.Lock()
	defer fileMemorySnapshotMu.Unlock()
	for _, root := range e.DurableRoots {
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
				if ok && (slices.Contains(e.IDs, rec.ID) || (rec.Source.SessionID != "" && slices.Contains(e.Aliases, rec.Source.SessionID))) {
					if err := removeSessionMemoryFile(path); err != nil {
						return err
					}
				}
			}
		}
		// Regenerate even on retry after unlink but before entrypoint update.
		if err := GenerateMemoryEntrypoint(root); err != nil {
			return err
		}
	}
	return nil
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
