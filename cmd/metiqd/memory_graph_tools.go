package main

import (
	"metiq/internal/agent"
	"metiq/internal/agent/toolbuiltin"
	"metiq/internal/memory"
)

func registerMemoryGraphTools(tools *agent.ToolRegistry, store memory.Store) {
	if _, ready := memory.MemoryAuthorityReadiness(store); !ready {
		return
	}
	read := toolbuiltin.MemoryGraphDef
	tools.RegisterWithDescriptor(read.Name, toolbuiltin.MemoryGraphTool(store), agent.ToolDescriptor{
		Name: read.Name, Description: read.Description, InputJSONSchema: read.InputJSONSchema,
		Traits: agent.ToolTraits{ReadOnly: true, ConcurrencySafe: true},
	})
	put := toolbuiltin.MemoryLinkPutDef
	tools.RegisterWithDef(put.Name, toolbuiltin.MemoryLinkPutTool(store), put)
	remove := toolbuiltin.MemoryLinkRemoveDef
	tools.RegisterWithDescriptor(remove.Name, toolbuiltin.MemoryLinkRemoveTool(store), agent.ToolDescriptor{
		Name: remove.Name, Description: remove.Description, InputJSONSchema: remove.InputJSONSchema,
		Traits: agent.ToolTraits{Destructive: true},
	})
}
