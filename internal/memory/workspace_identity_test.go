package memory

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/workspace"
)

func TestWorkspaceIdentityAliasesAndRebind(t *testing.T) {
	state, root := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "Project")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	ws := workspace.ConfiguredMemoryWorkspace{Path: path}
	r := NewWorkspaceIdentities(state)
	id, err := r.Resolve(ws)
	if err != nil || id == "" {
		t.Fatalf("mint: %q, %v", id, err)
	}
	r = NewWorkspaceIdentities(state) // New process view of daemon-owned state.
	assertID := func(alias string) {
		t.Helper()
		if got, err := r.Resolve(workspace.ConfiguredMemoryWorkspace{Path: alias}); got != id || err != nil {
			t.Fatalf("resolve %q: %q, %v; want %s", alias, got, err, id)
		}
	}
	assertID(path + string(os.PathSeparator))
	alias := filepath.Join(root, "project-link")
	linkErr := os.Symlink(path, alias)
	if linkErr == nil {
		assertID(alias)
	} else {
		t.Logf("symlink unavailable: %v", linkErr)
	}
	lower := filepath.Join(root, "project")
	if _, err := os.Stat(lower); err == nil {
		assertID(lower)
	} else {
		if err := os.Mkdir(lower, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Resolve(workspace.ConfiguredMemoryWorkspace{Path: lower}); !errors.Is(err, ErrWorkspaceRebindRequired) {
			t.Fatalf("case-distinct path: %v", err)
		}
	}
	if other, err := r.Resolve(workspace.ConfiguredMemoryWorkspace{AgentID: "Builder", Path: path}); err != nil || other == "" || other == id {
		t.Fatalf("explicit agent slot: %q, %v", other, err)
	}
	moved := filepath.Join(root, "Moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	ws.Path = moved
	if linkErr == nil {
		// Leaving an alias at the old location isn't approval to bind the move.
		if err := os.Symlink(moved, path); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Resolve(workspace.ConfiguredMemoryWorkspace{Path: alias}); !errors.Is(err, ErrWorkspaceRebindRequired) {
			t.Fatalf("retargeted path bound silently: %v", err)
		}
	}
	if got, err := r.Resolve(ws); got != "" || !errors.Is(err, ErrWorkspaceRebindRequired) {
		t.Fatalf("move silently bound: %q, %v", got, err)
	}
	if err := r.Rebind("", "wrong-id", moved, "move project"); err == nil {
		t.Fatal("wrong ID accepted")
	}
	if err := r.Rebind("", id, moved, ""); err == nil {
		t.Fatal("unaudited rebind accepted")
	}
	if err := r.Rebind("", id, moved, "move project"); err != nil {
		t.Fatal(err)
	}
	r = NewWorkspaceIdentities(state)
	assertID(moved)
	if linkErr == nil {
		assertID(alias)
	}
	ledger, err := r.load()
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger.Rebinds) != 1 {
		t.Fatalf("audit = %+v", ledger.Rebinds)
	}
	audit := ledger.Rebinds[0]
	if audit.Reason != "move project" || audit.ID != id || filepath.Base(audit.From) != "Project" || filepath.Base(audit.To) != "Moved" || audit.At.IsZero() {
		t.Fatalf("audit = %+v", audit)
	}
	if _, err := os.Stat(filepath.Join(moved, WorkspaceIdentityFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace tree contains registry: %v", err)
	}
}

func TestWorkspaceIdentityConcurrentFirstUseAndInvalidState(t *testing.T) {
	state, root := t.TempDir(), t.TempDir()
	r := NewWorkspaceIdentities(state)
	ws := workspace.ConfiguredMemoryWorkspace{Path: root}
	type result struct {
		id  string
		err error
	}
	start, done := make(chan struct{}), make(chan result, 8)
	for range cap(done) {
		go func() { <-start; id, err := r.Resolve(ws); done <- result{id, err} }()
	}
	close(start)
	var id string
	for range cap(done) {
		got := <-done
		if got.err != nil || got.id == "" || (id != "" && got.id != id) {
			t.Fatalf("concurrent first use: %+v, expected %q", got, id)
		}
		id = got.id
	}
	if _, err := r.Resolve(workspace.ConfiguredMemoryWorkspace{Path: state}); err == nil {
		t.Fatal("workspace contains daemon state")
	}
	path := filepath.Join(state, WorkspaceIdentityFilename)
	if err := os.WriteFile(path, []byte(`{"version":2,"slots":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(ws); err == nil {
		t.Fatal("unsupported ledger accepted")
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), `"version":2`) {
		t.Fatalf("ledger changed: %s, %v", b, err)
	}
}

func TestBindLegacyWorkspace(t *testing.T) {
	configured := []LegacyWorkspaceBinding{
		{Workspace: workspace.ConfiguredMemoryWorkspace{Path: "/Users/Owner/Work"}, ID: "minted-work"},
		{Workspace: workspace.ConfiguredMemoryWorkspace{AgentID: "build", Path: "/Build"}, ID: "minted-build"},
		{Workspace: workspace.ConfiguredMemoryWorkspace{AgentID: "test", Path: "/BUILD"}, ID: "minted-test"},
		{Workspace: workspace.ConfiguredMemoryWorkspace{AgentID: "future", Path: "/Future"}},
	}
	for _, tc := range []struct {
		name     string
		keywords []string
		want     LegacyWorkspaceBinding
		reason   LegacyWorkspaceQuarantineReason
	}{
		{"unique", []string{"plain keyword", "memory_workspace:/users/owner/work"}, configured[0], ""},
		{"unminted dry run", []string{"memory_workspace:/future"}, configured[3], ""},
		{"missing", nil, LegacyWorkspaceBinding{}, LegacyWorkspaceUnmatched},
		{"unknown", []string{"memory_workspace:/work-alias"}, LegacyWorkspaceBinding{}, LegacyWorkspaceUnmatched},
		{"case collision", []string{"memory_workspace:/build"}, LegacyWorkspaceBinding{}, LegacyWorkspaceAmbiguous},
		{"conflicting claims", []string{"memory_workspace:/users/owner/work", "memory_workspace:/unknown"}, LegacyWorkspaceBinding{}, LegacyWorkspaceAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := BindLegacyWorkspace(tc.keywords, configured)
			if got != tc.want || reason != tc.reason {
				t.Fatalf("binding = %+v, %s; want %+v, %s", got, reason, tc.want, tc.reason)
			}
		})
	}
}
