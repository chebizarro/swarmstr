package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestForgetManagedArchiveKeepsOtherSession(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	forgotten := filepath.Join(root, "a_b-20260101T000000Z.jsonl")
	other := filepath.Join(root, "a_b-20260102T000000Z.jsonl")
	if err := os.WriteFile(forgotten, []byte("{\"session_id\":\"a:b\",\"text\":\"forgotten\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("{\"session_id\":\"a/b\",\"text\":\"preserved\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := eraseOwnedTranscriptArchives(context.Background(), root, []string{"a:b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(forgotten); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("forgotten archive: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("other archive: %v", err)
	}
}
