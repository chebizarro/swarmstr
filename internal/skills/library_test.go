package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const testLibraryManifest = "---\nname: Library Test\ndescription: Bounded native skill\nallowed-tools: []\n---\nBody."

func TestLibraryRevisionOwnershipPolicyAndActivation(t *testing.T) {
	ctx := context.Background()
	l := Library{Root: filepath.Join(t.TempDir(), "library")}
	alice := LibraryActor{Profile: "alice", Authority: func() error { return nil }}
	bob := LibraryActor{Profile: "bob", Authority: func() error { return nil }}
	r, err := l.Save(ctx, alice, LibrarySaveRequest{Slug: "owned", Content: testLibraryManifest, Files: []LibraryFile{{Path: "notes.txt", Content: "original"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Read(bob, r.Entry.ID, ""); err == nil {
		t.Fatal("other profile saw a private skill")
	}
	pins, _, err := l.ChangeSelections(alice, nil, "attach", r.Entry.ID, r.Entry.Revision)
	if err != nil {
		t.Fatal(err)
	}
	edit := LibrarySaveRequest{ID: r.Entry.ID, Expected: r.Entry.Revision, Slug: "owned", Content: testLibraryManifest + " Changed.", RetainFiles: []string{"notes.txt"}}
	if _, err := l.Save(ctx, alice, edit, func(context.Context, string, string, InstallRecord) error {
		return errors.New("before_install refused")
	}); err == nil {
		t.Fatal("policy denial published a revision")
	}
	original, err := l.Read(alice, r.Entry.ID, "")
	if err != nil || original.Entry.Revision != r.Entry.Revision {
		t.Fatalf("active changed on denial: %+v %v", original, err)
	}
	next, err := l.Save(ctx, alice, edit, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.Entry.Revision == r.Entry.Revision {
		t.Fatal("different content reused previous revision")
	}
	if _, err := l.Save(ctx, alice, edit, nil); err == nil {
		t.Fatal("stale revision accepted")
	}
	selected, err := l.LoadSelections(pins)
	if err != nil || len(selected) != 1 || selected[0].Manifest.Body != "Body." || selected[0].Manifest.AllowedTools == nil {
		t.Fatalf("pin drift or widened allowlist: %v %v", selected, err)
	}
	dir, _ := l.revisionDir(r.Entry.ID, r.Entry.Revision)
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("tamper"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.LoadSelections(pins); err == nil {
		t.Fatal("tampered revision loaded")
	}
	if _, err := l.Mutate(ctx, alice, r.Entry.ID, next.Entry.Revision, "disable", ""); err != nil {
		t.Fatal(err)
	}
	if selected, err := l.LoadSelections(pins); err != nil || len(selected) != 0 {
		t.Fatalf("disabled pin: %v %v", selected, err)
	}
}
func TestLibraryUploadOwnerOffsetsAndCommit(t *testing.T) {
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	f, err := w.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte(testLibraryManifest)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	l := Library{Root: filepath.Join(t.TempDir(), "library")}
	alice := LibraryActor{Profile: "alice", Authority: func() error { return nil }}
	begin, err := l.Upload(ctx, alice, LibraryUploadRequest{Action: "begin", Slug: "uploaded", Size: archive.Len(), SHA256: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := begin.(map[string]any)["uploadId"].(string)
	t.Cleanup(func() { libraryLock.Lock(); delete(libraryUploads, id); libraryLock.Unlock() })
	chunk := LibraryUploadRequest{Action: "chunk", UploadID: id, Data: base64.StdEncoding.EncodeToString(archive.Bytes())}
	bob := alice
	bob.Profile = "bob"
	if _, err := l.Upload(ctx, bob, chunk, nil); err == nil {
		t.Fatal("cross-profile write")
	}
	for i := 0; i < 2; i++ {
		if _, err := l.Upload(ctx, alice, chunk, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []string{"published", "unchanged"} {
		out, err := l.Upload(ctx, alice, LibraryUploadRequest{Action: "commit", UploadID: id}, nil)
		if err != nil || out.(LibraryReceipt).State != state {
			t.Fatalf("commit: %v %v", out, err)
		}
	}
}
