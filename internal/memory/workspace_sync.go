package memory

import (
	"errors"
	"slices"

	"github.com/google/uuid"
	"metiq/internal/workspace"
)

var ErrUnboundWorkspace = errors.New("unbound_workspace")

func workspacePortableIDs(slot workspaceIdentity) []string {
	if slot.PortableID == "" {
		return slot.PortableAliases
	}
	return append([]string{slot.PortableID}, slot.PortableAliases...)
}

// PortableWorkspaceID lazily mints an outbound ID for an existing local slot.
func (r *WorkspaceIdentities) PortableWorkspaceID(localID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return "", err
	}
	for key, slot := range state.Slots {
		if slot.ID != localID {
			continue
		}
		if slot.PortableID != "" {
			return slot.PortableID, nil
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return "", err
		}
		slot.PortableID = id.String()
		state.Slots[key] = slot
		if err := r.save(state); err != nil {
			return "", err
		}
		return slot.PortableID, nil
	}
	return "", ErrUnboundWorkspace
}

// ResolvePortableWorkspace never mints or guesses a slot. The caller supplies
// current daemon configuration, not a path or slot claimed by the sender.
func (r *WorkspaceIdentities) ResolvePortableWorkspace(portable string, configured []workspace.ConfiguredMemoryWorkspace) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return "", err
	}
	for _, ws := range configured {
		slot, ok := state.Slots[ws.AgentID]
		if !ok || !slices.Contains(workspacePortableIDs(slot), portable) {
			continue
		}
		path, info, err := r.workspacePath(ws.Path)
		if err != nil {
			return "", err
		}
		if !matchesWorkspace(slot.Path, path, info) {
			return "", ErrWorkspaceRebindRequired
		}
		return slot.ID, nil
	}
	return "", ErrUnboundWorkspace
}

// MapPortableWorkspace is an operator-only maintenance primitive. The caller
// authenticates the operator and resolves ws from local daemon configuration.
// An inbound alias must not replace an outbound ID already published.
func (r *WorkspaceIdentities) MapPortableWorkspace(ws workspace.ConfiguredMemoryWorkspace, portable string) error {
	if !syncUUID(portable) {
		return errors.New("invalid portable workspace UUID")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return err
	}
	path, info, err := r.workspacePath(ws.Path)
	if err != nil {
		return err
	}
	for key, slot := range state.Slots {
		if slot.ID == portable || (key != ws.AgentID && slices.Contains(workspacePortableIDs(slot), portable)) {
			return errors.New("portable workspace UUID already bound")
		}
	}
	slot, exists := state.Slots[ws.AgentID]
	if exists && !matchesWorkspace(slot.Path, path, info) {
		return ErrWorkspaceRebindRequired
	}
	if slices.Contains(workspacePortableIDs(slot), portable) {
		return nil
	}
	if !exists {
		id, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		slot = workspaceIdentity{ID: id.String(), Path: path}
	}
	if slot.PortableID == "" {
		slot.PortableID = portable
	} else {
		slot.PortableAliases = append(slot.PortableAliases, portable)
	}
	state.Slots[ws.AgentID] = slot
	return r.save(state)
}

// syncReceiveBindings snapshots trusted workspace bindings before locking
// the graph authority. A changed or missing configured path stays unbound;
// only the explicit workspace-mapped notification retries that dependency.
type syncReceiveBindings struct {
	binding    PartitionBinding
	workspaces map[string]string
}

func (c *MemorySyncCodec) receiveBindings() (syncReceiveBindings, error) {
	b := syncReceiveBindings{binding: PartitionBinding{OwnerPubKey: c.Space.Owner.Hex(), AgentID: c.LocalAgentID}}
	r := c.Workspaces
	if r == nil || len(c.ConfiguredWorkspaces) == 0 {
		return b, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.load()
	if err != nil {
		return b, err
	}
	b.workspaces = map[string]string{}
	for _, ws := range c.ConfiguredWorkspaces {
		slot, ok := state.Slots[ws.AgentID]
		if !ok {
			continue
		}
		path, info, err := r.workspacePath(ws.Path)
		if err != nil || !matchesWorkspace(slot.Path, path, info) {
			continue
		}
		for _, id := range workspacePortableIDs(slot) {
			b.workspaces[id] = slot.ID
		}
	}
	return b, nil
}
func (b syncReceiveBindings) partition(part SyncPartition) (string, error) {
	if !part.valid() {
		return "", ErrSyncIneligible
	}
	local := b.binding
	if part.Scope == MemoryRecordScopeProject {
		local.WorkspaceID = b.workspaces[part.WorkspaceID]
		if local.WorkspaceID == "" {
			return "", ErrUnboundWorkspace
		}
	}
	return local.Key(part.Scope)
}
