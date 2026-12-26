package main

import (
	"log"
	"strings"

	"metiq/internal/gateway/userprofiles"
	"metiq/internal/memory"
	"metiq/internal/nostr/nostrhex"
)

// The startup recovery path has no authenticated request, so only the
// daemon's resident binding can authorize an owner-scoped directory.
func daemonDurableMemoryRoots(bindings memory.LegacyWriteBindings, configuredResident string, profiles *userprofiles.Manager) []memory.DurableRootBinding {
	resident := bindings.SoleResidentPubKey
	if configuredResident = strings.TrimSpace(configuredResident); configuredResident != "" {
		resident = ""
		if configured, err := nostrhex.PubKey(configuredResident); err == nil && profiles != nil {
			for _, profile := range profiles.List() {
				if pk, err := nostrhex.PubKey(profile.ID); err == nil && pk.Hex() == configured.Hex() {
					resident = pk.Hex()
					break
				}
			}
		}
	}
	if resident == "" {
		log.Print("memory: owner-scoped durable roots refused without a resident binding")
		return nil
	}
	owner := memory.PartitionBinding{OwnerPubKey: resident}
	var roots []memory.DurableRootBinding
	seen := map[string]string{}
	add := func(path, scope string, binding memory.PartitionBinding) {
		if strings.TrimSpace(path) == "" {
			return
		}
		root, err := memory.BindDurableRoot(path, scope, binding)
		if err != nil {
			log.Printf("memory: durable root refused path=%q: %v", path, err)
			return
		}
		if key, ok := seen[root.RootDir]; ok {
			if key != root.PartitionKey {
				seen[root.RootDir] = ""
				log.Printf("memory: ambiguous durable root refused path=%q", root.RootDir)
			}
			return
		}
		seen[root.RootDir] = root.PartitionKey
		roots = append(roots, root)
	}
	add(memory.UserDurableMemoryRoot(), memory.MemoryRecordScopeUser, owner)
	for _, id := range bindings.AgentIDs {
		agent := owner
		agent.AgentID = id
		add(memory.AgentDurableMemoryRoot(id), memory.MemoryRecordScopeAgent, agent)
	}
	if bindings.WorkspaceIDs != nil {
		for _, ws := range bindings.Workspaces {
			id, err := bindings.WorkspaceIDs.Resolve(ws.Workspace)
			if err != nil {
				log.Printf("memory: durable workspace refused path=%q: %v", ws.Workspace.Path, err)
				continue
			}
			project := owner
			project.WorkspaceID = id
			add(ws.Workspace.Path, memory.MemoryRecordScopeProject, project)
		}
	}
	out := roots[:0]
	for _, r := range roots {
		if seen[r.RootDir] != "" {
			out = append(out, r)
		}
	}
	return out
}
