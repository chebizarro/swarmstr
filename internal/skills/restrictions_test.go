package skills

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSkillCannotWidenPermissions(t *testing.T) {
	var absent, empty, limited Manifest
	for _, entry := range []struct {
		data     string
		manifest *Manifest
	}{{"name: demo", &absent}, {"allowed-tools: []", &empty}, {"allowed-tools: [read, exec]", &limited}} {
		if err := yaml.Unmarshal([]byte(entry.data), entry.manifest); err != nil {
			t.Fatal(err)
		}
	}
	policy := map[string]bool{"read": true, "exec": false, "other": true}
	if got := absent.RestrictTools(policy); !got["other"] {
		t.Fatal("absent restriction changed permission")
	}
	if got := empty.RestrictTools(policy); empty.AllowedTools == nil || len(got) != 0 {
		t.Fatal("explicit empty did not deny")
	}
	if got := limited.RestrictTools(policy); len(got) != 1 || !got["read"] || got["exec"] {
		t.Fatalf("bad intersection: %v", got)
	}
}

func TestSkillPathActivation(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "src", "real.go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(workspace, "src", "escape.go")); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Paths: []string{"src/**/*.go"}}
	if !m.MatchesPaths(workspace, "src/real.go") || m.MatchesPaths(workspace) || m.MatchesPaths(workspace, "src/escape.go") || m.MatchesPaths(workspace, "src/../src/real.go") {
		t.Fatal("unexpected activation")
	}
}

func TestSkillAlwaysCannotBypassPlatform(t *testing.T) {
	s := &Skill{Manifest: Manifest{Metadata: &SkillMetadata{OpenClaw: &OpenClawMeta{Always: true, OS: []string{"macos"}, Requires: &OpenClawRequires{Bins: []string{"missing"}}}}}}
	for osName, want := range map[string]bool{"darwin": true, "linux": false} {
		r := resolveSkill(s, SkillSourceWorkspace, SkillConfigEntry{}, nil, RequirementEvalContext{CurrentOS: osName, HasBin: func(string) bool { return false }})
		if r.PromptEligible != want {
			t.Fatalf("%s eligibility %v", osName, r.PromptEligible)
		}
	}
}
