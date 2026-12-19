//go:build unix

package installer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"metiq/internal/skills"
)

func TestSkillInstallPolicyFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		allow      bool
	}{
		{"allow", `[ "${METIQ_POLICY_TEST_SECRET-unset}" = unset ] || exit 1
 IFS= read -r req || :
 case "$req" in *'"event":"before_install"'*'"operation":"ingest"'*) ;; *) exit 2;; esac
 printf '%s' '{"decision":"allow"}'`, true},
		{"deny", `printf '%s' '{"decision":"deny","reason":"denied"}'`, false},
		{"warn", `printf '%s' '{"decision":"warn","reason":"manual review"}'`, false},
		{"invalid", `printf '%s' '{"decision":"allow"} extra'`, false},
		{"failed", `printf '%s' '{"decision":"allow"}'; exit 3`, false},
		{"empty", `exit 0`, false},
		{"oversized", `printf '%070000d' 0`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("METIQ_POLICY_TEST_SECRET", "not inherited")
			command := filepath.Join(t.TempDir(), "policy")
			if err := os.WriteFile(command, []byte("#!/bin/sh\n"+tc.body+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			source, root := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(source, "SKILL.md"), []byte("---\nname: demo\ndescription: Demonstrates a pinned skill.\n---\nRead the workspace documentation.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			digest, err := skills.SnapshotSkillTree(source, "")
			if err != nil {
				t.Fatal(err)
			}
			record, err := InstallSkill(t.Context(), SkillSource{Kind: "local", Origin: source, Name: "demo", Digest: digest, PolicyCommand: command}, root)
			if (err == nil) != tc.allow {
				t.Fatalf("install decision = %+v, %v", record, err)
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.allow && len(entries) != 0 {
				t.Fatalf("failed policy left artifacts: %v", entries)
			}
			if tc.allow {
				if loaded, err := skills.ReadInstallRecord(filepath.Join(root, "demo")); err != nil || loaded.Digest != digest {
					t.Fatalf("missing policy-approved lockfile: %+v, %v", loaded, err)
				}
			}
		})
	}
}

func TestSkillInstallPolicyWarningRequiresAcknowledgement(t *testing.T) {
	command := filepath.Join(t.TempDir(), "policy")
	if err := os.WriteFile(command, []byte(`#!/bin/sh
printf '%s' '{"decision":"warn","reason":"review demo"}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	req := SkillInstallPolicyRequest{TargetName: "demo", Operation: "dependency"}
	for _, accept := range []bool{false, true} {
		calls := 0
		ctx := WithSkillWarningAcknowledgement(t.Context(), func(_ context.Context, got SkillInstallPolicyRequest, warning string) bool {
			calls++
			if got.TargetName != req.TargetName || got.Operation != req.Operation || warning != "review demo" {
				t.Fatalf("wrong warning: %+v %q", got, warning)
			}
			return accept
		})
		if err := CheckSkillInstallPolicy(ctx, command, req); (err == nil) != accept || calls != 1 {
			t.Fatalf("accept=%v calls=%d err=%v", accept, calls, err)
		}
	}
	if err := CheckSkillInstallPolicy(t.Context(), command, req); err == nil {
		t.Fatal("unattended warning allowed")
	}
}
