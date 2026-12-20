package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/skills"
)

func TestSkillInstallStagedAndPinned(t *testing.T) {
	source, root := t.TempDir(), t.TempDir()
	input := filepath.Join(source, "SKILL.md")
	write := func(p, data string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(input, "---\nname: demo\ndescription: Demonstrates a pinned skill.\n---\nRead the workspace documentation.\n")
	pin, err := skills.SnapshotSkillTree(source, "")
	if err != nil {
		t.Fatal(err)
	}
	opts := SkillSource{Kind: "local", Origin: source, Name: "demo", Digest: pin}
	ctx := context.Background()
	opts.Verify = func(context.Context, skills.InstallRecord) error { return errors.New("unavailable verifier") }
	if _, err := InstallSkill(ctx, opts, root); err == nil {
		t.Fatal("accepted failed verifier")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("staging leaked: %v", entries)
	}
	opts.Verify = nil
	rec, err := InstallSkill(ctx, opts, root)
	if err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(root, "demo", "SKILL.md")
	loaded, err := skills.LoadSkillMD(active)
	if err != nil || loaded.Provenance != rec {
		t.Fatalf("lockfile not loaded: %+v %v", loaded, err)
	}
	write(input, "changed")
	if _, err := InstallSkill(ctx, opts, root); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("unexpected mismatch result: %v", err)
	}
	if _, err := skills.LoadSkillMD(active); err != nil {
		t.Fatalf("active skill changed: %v", err)
	}
	write(active, "changed")
	if _, err := skills.LoadSkillMD(active); err == nil {
		t.Fatal("modified install loaded")
	}
}
