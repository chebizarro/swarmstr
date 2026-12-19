package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Managed archives can be re-opened by session tooling. Inspect the session
// ID in every row rather than deleting on a lossy sanitized filename alone.
func eraseOwnedTranscriptArchives(ctx context.Context, root string, sessions []string) error {
	if root == "" {
		return nil
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if resolved != root {
		return errors.New("session archive directory is not canonical")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		candidate := false
		for _, id := range sessions {
			safe := strings.NewReplacer("/", "_", ":", "_", "\\", "_").Replace(id)
			if strings.HasPrefix(entry.Name(), safe+"-") {
				candidate = true
				break
			}
		}
		if !candidate {
			continue
		}
		path := filepath.Join(root, entry.Name())
		owns, err := archivedTranscriptBelongsTo(ctx, path, sessions)
		if err != nil {
			return err
		}
		if owns {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func archivedTranscriptBelongsTo(ctx context.Context, path string, sessions []string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	match, other := false, false
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var row struct {
			SessionID string `json:"session_id"`
		}
		if err := decoder.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, err
		}
		if slices.Contains(sessions, row.SessionID) {
			match = true
		} else {
			other = true
		}
		if match && other {
			return false, errors.New("managed transcript archive mixes session identities")
		}
	}
	return match, nil
}
