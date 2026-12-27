package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"metiq/internal/workspace"
)

const WorkspaceIdentityFilename = "memory-workspaces.json"

// WorkspaceIdentities persists local project partition identifiers. Callers
// must hold the daemon OS state lock and share one registry across goroutines.
type WorkspaceIdentities struct {
	mu  sync.Mutex
	dir string
}

func NewWorkspaceIdentities(daemonStateDir string) *WorkspaceIdentities {
	return &WorkspaceIdentities{dir: daemonStateDir}
}

type workspaceIdentityState struct {
	Version int                          `json:"version"`
	Slots   map[string]workspaceIdentity `json:"slots"` // Empty key is the shared slot.
	Rebinds []workspaceRebind            `json:"rebinds,omitempty"`
}

type workspaceIdentity struct {
	ID              string   `json:"id"`
	Path            string   `json:"path"`
	PortableID      string   `json:"portable_id,omitempty"`
	PortableAliases []string `json:"portable_aliases,omitempty"`
}

type workspaceRebind struct {
	AgentID string    `json:"agent_id"`
	ID      string    `json:"id"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
}

var ErrWorkspaceRebindRequired = errors.New("memory workspace path changed; explicit rebind required")

// Resolve returns a slot's ID or mints it on first use. Directory identity is
// used to compare aliases, not as a durable key (inode numbers can be reused).
func (r *WorkspaceIdentities) Resolve(ws workspace.ConfiguredMemoryWorkspace) (string, error) {
	return r.resolve(ws, true)
}

// Lookup resolves an existing configured workspace binding without minting one.
func (r *WorkspaceIdentities) Lookup(ws workspace.ConfiguredMemoryWorkspace) (string, error) {
	return r.resolve(ws, false)
}

func (r *WorkspaceIdentities) resolve(ws workspace.ConfiguredMemoryWorkspace, mint bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return "", err
	}
	path, info, err := r.workspacePath(ws.Path)
	if err != nil {
		return "", err
	}
	if current, ok := state.Slots[ws.AgentID]; ok {
		if !matchesWorkspace(current.Path, path, info) {
			return "", fmt.Errorf("%w: slot %q (ID %s)", ErrWorkspaceRebindRequired, ws.AgentID, current.ID)
		}
		return current.ID, nil
	}
	if !mint {
		return "", nil
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	state.Slots[ws.AgentID] = workspaceIdentity{ID: id.String(), Path: path}
	if err := r.save(state); err != nil {
		return "", err
	}
	return id.String(), nil
}

// Rebind changes an existing slot's path without changing its ID. The old and
// new paths and required operator reason commit atomically with the binding.
func (r *WorkspaceIdentities) Rebind(agentID, expectedID, newPath, reason string) error {
	if strings.TrimSpace(reason) == "" || !utf8.ValidString(reason) || !filepath.IsAbs(newPath) {
		return errors.New("memory workspace rebind requires an absolute path and a reason")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return err
	}
	current, ok := state.Slots[agentID]
	if !ok || current.ID != expectedID {
		return errors.New("memory workspace rebind requires the existing slot ID")
	}
	path, info, err := r.workspacePath(newPath)
	if err != nil {
		return err
	}
	if matchesWorkspace(current.Path, path, info) {
		return nil
	}
	state.Rebinds = append(state.Rebinds, workspaceRebind{AgentID: agentID, ID: current.ID, From: current.Path, To: path, Reason: strings.TrimSpace(reason), At: time.Now().UTC()})
	state.Slots[agentID] = workspaceIdentity{ID: current.ID, Path: path}
	return r.save(state)
}

func (r *WorkspaceIdentities) workspacePath(raw string) (string, os.FileInfo, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return "", nil, errors.New("memory workspace requires a valid directory path")
	}
	// Resolve links before Abs cleans the path: link/.. traverses the
	// parent of link's target, not the parent of the link itself.
	path, err := filepath.EvalSymlinks(raw)
	if err == nil && !filepath.IsAbs(path) {
		path, err = filepath.Abs(path)
		if err == nil {
			path, err = filepath.EvalSymlinks(path)
		}
	}
	if err != nil {
		return "", nil, fmt.Errorf("resolve memory workspace: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		return "", nil, errors.New("memory workspace is not a directory")
	}
	statePath, err := filepath.EvalSymlinks(r.dir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve daemon state directory: %w", err)
	}
	for dir := statePath; ; dir = filepath.Dir(dir) {
		ancestor, err := os.Stat(dir)
		if err != nil {
			return "", nil, err
		}
		if os.SameFile(ancestor, info) {
			return "", nil, errors.New("memory workspace cannot contain the daemon state directory")
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return path, info, nil
}

func matchesWorkspace(boundPath, path string, info os.FileInfo) bool {
	if boundPath == path {
		return true
	}
	// Do not allow a previously canonical path to become a symlink to a new
	// workspace without a rebind.
	resolved, err := filepath.EvalSymlinks(boundPath)
	if err != nil || resolved != boundPath {
		return false
	}
	bound, err := os.Stat(boundPath)
	return err == nil && os.SameFile(bound, info)
}

func (r *WorkspaceIdentities) load() (workspaceIdentityState, error) {
	s := workspaceIdentityState{}
	if !filepath.IsAbs(r.dir) {
		return s, errors.New("memory workspace identities require an absolute daemon state directory")
	}
	path := filepath.Join(r.dir, WorkspaceIdentityFilename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return workspaceIdentityState{Version: 1, Slots: make(map[string]workspaceIdentity)}, nil
	}
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() {
		return s, errors.New("memory workspace identity ledger is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil || s.Version != 1 || s.Slots == nil {
		return s, errors.New("invalid or unsupported memory workspace identity ledger")
	}
	ids := make(map[string]bool, len(s.Slots))
	for _, identity := range s.Slots {
		id, err := uuid.Parse(identity.ID)
		if err != nil || id == uuid.Nil || identity.ID != id.String() || ids[identity.ID] || !filepath.IsAbs(identity.Path) {
			return s, errors.New("invalid binding in memory workspace identity ledger")
		}
		ids[identity.ID] = true
	}
	for _, identity := range s.Slots {
		for _, portable := range workspacePortableIDs(identity) {
			if !syncUUID(portable) || ids[portable] {
				return s, errors.New("invalid portable workspace identity")
			}
			ids[portable] = true
		}
	}
	return s, nil
}

func (r *WorkspaceIdentities) save(state workspaceIdentityState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, WorkspaceIdentityFilename), data, 0o600)
}
