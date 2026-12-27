package main

// main_catalog.go — Model catalog, tool catalog, extension helpers, and
// config resolution functions.
//
// Extracted from main.go to reduce god-file size. All functions remain in
// package main and reference the same globals/helpers as before.

import (
	"fmt"
	"log"
	"sort"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/catalog"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	mediapkg "metiq/internal/media"
	"metiq/internal/memory"
	pluginmanager "metiq/internal/plugins/manager"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

// ---------------------------------------------------------------------------
// Model catalog
// ---------------------------------------------------------------------------

func defaultModelsCatalog(configProviders map[string]state.ProviderEntry) []map[string]any {
	providers := make(map[string]catalog.ProviderConfig, len(configProviders))
	for providerID, entry := range configProviders {
		providers[providerID] = catalog.ProviderConfig{Enabled: entry.Enabled, Model: entry.Model}
	}
	return catalog.ToMaps(catalog.DefaultRegistry(providers).List())
}

func defaultToolProfiles() []map[string]any {
	return agent.ProfilesAsResponse()
}

// configuredTranscriber returns a Transcriber based on the live config's
// extra.media_understanding.transcriber field, or nil if not specified there.
func configuredTranscriber(cfg state.ConfigDoc) mediapkg.Transcriber {
	mu, ok := cfg.Extra["media_understanding"].(map[string]any)
	if !ok {
		return nil
	}
	name, _ := mu["transcriber"].(string)
	if strings.TrimSpace(name) == "" {
		return nil
	}
	t, err := mediapkg.ResolveTranscriber(name)
	if err != nil {
		log.Printf("media transcriber config: %v", err)
		return nil
	}
	return t
}

func configuredPDFAllowedRoots(cfg state.ConfigDoc) []string {
	if toolsExtra, ok := cfg.Extra["tools"].(map[string]any); ok {
		if pdfExtra, ok := toolsExtra["pdf"].(map[string]any); ok {
			if roots, ok := extensionPolicyList(pdfExtra, "allowed_roots"); ok && len(roots) > 0 {
				return roots
			}
		}
	}
	return []string{workspace.ResolveWorkspaceDir(cfg, "")}
}

func supportedMethods(cfg state.ConfigDoc) []string {
	base := append([]string{}, methods.SupportedMethods()...)
	seen := map[string]struct{}{}
	for _, method := range base {
		seen[method] = struct{}{}
	}
	for _, method := range extensionGatewayMethods(cfg) {
		if _, ok := seen[method]; ok {
			continue
		}
		seen[method] = struct{}{}
		base = append(base, method)
	}
	sort.Strings(base)
	return base
}

func memoryEditorGatewayMethods(names []string, store memory.Store) []string {
	if memory.MemoryEditorAuthority(store) != nil {
		return methods.WithMemoryEditorMethods(names)
	}
	return names
}

func gatewayWSMethods(cfg state.ConfigDoc) []string {
	names := supportedMethods(cfg)
	out := make([]string, 0, len(names)+3)
	for _, name := range names {
		// The bridge requires signed Nostr envelope tags, unavailable in WS RPC.
		if !strings.HasPrefix(name, "soulfactory.") {
			out = append(out, name)
		}
	}
	return append(out, methods.MethodNodeInvokeCancel, methods.MethodNodeArtifactUpload, gatewayws.MethodEventsList, gatewayws.MethodEventsSubscribe, gatewayws.MethodEventsUnsubscribe)
}

func extensionGatewayMethods(cfg state.ConfigDoc) []string {
	if cfg.Extra == nil {
		return nil
	}
	rawExt, ok := cfg.Extra["extensions"].(map[string]any)
	if !ok {
		return nil
	}
	rawEntries, ok := rawExt["entries"].(map[string]any)
	if !ok {
		return nil
	}
	methodsOut := make([]string, 0)
	seen := map[string]struct{}{}
	push := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || methods.IsMeetingTranscriptMethod(v) || methods.IsMemoryEditorMethod(v) || methods.IsMemorySyncMethod(v) {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		methodsOut = append(methodsOut, v)
	}
	for pluginID, rawEntry := range rawEntries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		if !extensionEntryAllowed(rawExt, pluginID, entry) {
			continue
		}
		for _, key := range []string{"gateway_methods", "gatewayMethods"} {
			switch vals := entry[key].(type) {
			case []string:
				for _, method := range vals {
					push(method)
				}
			case []any:
				for _, raw := range vals {
					if method, ok := raw.(string); ok {
						push(method)
					}
				}
			}
		}
	}
	sort.Strings(methodsOut)
	return methodsOut
}

func extensionEntryAllowed(rawExt map[string]any, pluginID string, entry map[string]any) bool {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return false
	}
	if enabled, ok := rawExt["enabled"].(bool); ok && !enabled {
		return false
	}
	if load, ok := rawExt["load"].(bool); ok && !load {
		return false
	}
	denyList, denyValid := extensionPolicyList(rawExt, "deny")
	if !denyValid {
		log.Printf("WARNING: invalid plugins.deny list type, blocking all plugins (fail-closed)")
		return false
	}
	deny := map[string]struct{}{}
	for _, item := range denyList {
		deny[item] = struct{}{}
	}
	if _, blocked := deny[pluginID]; blocked {
		return false
	}
	allow, allowValid := extensionPolicyList(rawExt, "allow")
	if !allowValid {
		log.Printf("WARNING: invalid plugins.allow list type, blocking all plugins (fail-closed)")
		return false
	}
	if len(allow) > 0 {
		allowed := false
		for _, candidate := range allow {
			if candidate == pluginID {
				allowed = true
				break
			}
		}
		if !allowed {
			return false
		}
	}
	if enabled, ok := entry["enabled"].(bool); ok && !enabled {
		return false
	}
	return true
}

func extensionPolicyList(rawExt map[string]any, key string) ([]string, bool) {
	raw, exists := rawExt[key]
	if !exists {
		return nil, true
	}
	switch values := raw.(type) {
	case []string:
		return sanitizeStrings(values), true
	case []any:
		out := make([]string, 0, len(values))
		for _, item := range values {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return sanitizeStrings(out), true
	default:
		return nil, false
	}
}

type coreToolSection struct {
	ID    string
	Label string
}

type coreToolDef struct {
	ID                 string
	Label              string
	Description        string
	SectionID          string
	Profiles           []string
	RequiresRegistered bool
}

var coreToolSections = []coreToolSection{
	{ID: "fs", Label: "Files"},
	{ID: "runtime", Label: "Runtime"},
	{ID: "web", Label: "Web"},
	{ID: "memory", Label: "Memory"},
	{ID: "sessions", Label: "Sessions"},
	{ID: "ui", Label: "UI"},
	{ID: "messaging", Label: "Messaging"},
	{ID: "automation", Label: "Automation"},
	{ID: "fleet", Label: "Fleet"},
	{ID: "nodes", Label: "Nodes"},
	{ID: "agents", Label: "Agents"},
	{ID: "media", Label: "Media"},
}

var coreToolCatalog = []coreToolDef{
	{ID: "apply_patch", Label: "apply_patch", Description: "Patch files", SectionID: "fs", Profiles: []string{"coding"}},
	{ID: "read_pdf", Label: "read_pdf", Description: "Read local PDF files", SectionID: "fs", Profiles: []string{"coding"}},
	{ID: "memory_search", Label: "memory_search", Description: "Search memory index", SectionID: "memory", Profiles: []string{"coding"}},
	{ID: "memory_store", Label: "memory_store", Description: "Store memory entries", SectionID: "memory", Profiles: []string{"coding"}},
	{ID: "memory_delete", Label: "memory_delete", Description: "Delete memory entries", SectionID: "memory", Profiles: []string{"coding"}},
	{ID: "memory_graph", Label: "memory_graph", Description: "Read visible memory graph entries", SectionID: "memory", Profiles: []string{"coding"}, RequiresRegistered: true},
	{ID: "memory_link_put", Label: "memory_link_put", Description: "Create or revise an owned memory link", SectionID: "memory", Profiles: []string{"coding"}, RequiresRegistered: true},
	{ID: "memory_link_remove", Label: "memory_link_remove", Description: "Remove an owned memory link", SectionID: "memory", Profiles: []string{"coding"}, RequiresRegistered: true},
	{ID: "sessions_list", Label: "sessions_list", Description: "List sessions", SectionID: "sessions", Profiles: []string{"coding", "messaging"}},
	{ID: "session_spawn", Label: "session_spawn", Description: "Spawn sub-agent session", SectionID: "sessions", Profiles: []string{"coding"}},
	{ID: "subagents", Label: "subagents", Description: "Manage owned local subagent runs", SectionID: "sessions", Profiles: []string{"coding"}},
	{ID: "session_send", Label: "session_send", Description: "Send to session", SectionID: "sessions", Profiles: []string{"coding", "messaging"}},
	{ID: "canvas_update", Label: "canvas_update", Description: "Update shared canvas", SectionID: "ui", Profiles: []string{}},
	{ID: "add_reaction", Label: "add_reaction", Description: "Add emoji reaction", SectionID: "messaging", Profiles: []string{"messaging"}},
	{ID: "remove_reaction", Label: "remove_reaction", Description: "Remove emoji reaction", SectionID: "messaging", Profiles: []string{"messaging"}},
	{ID: "send_typing", Label: "send_typing", Description: "Send typing indicator", SectionID: "messaging", Profiles: []string{"messaging"}},
	{ID: "send_in_thread", Label: "send_in_thread", Description: "Send message in thread", SectionID: "messaging", Profiles: []string{"messaging"}},
	{ID: "edit_message", Label: "edit_message", Description: "Edit channel message", SectionID: "messaging", Profiles: []string{"messaging"}},
	{ID: "cron_add", Label: "cron_add", Description: "Schedule recurring task", SectionID: "automation", Profiles: []string{"coding"}},
	{ID: "cron_list", Label: "cron_list", Description: "List scheduled tasks", SectionID: "automation", Profiles: []string{"coding"}},
	{ID: "cron_remove", Label: "cron_remove", Description: "Remove scheduled task", SectionID: "automation", Profiles: []string{"coding"}},
	{ID: "social_plan_add", Label: "social_plan_add", Description: "Add social action plan", SectionID: "social", Profiles: []string{"coding"}},
	{ID: "social_plan_list", Label: "social_plan_list", Description: "List social plans & usage", SectionID: "social", Profiles: []string{"coding"}},
	{ID: "social_plan_remove", Label: "social_plan_remove", Description: "Remove social plan", SectionID: "social", Profiles: []string{"coding"}},
	{ID: "social_history", Label: "social_history", Description: "Query social action history", SectionID: "social", Profiles: []string{"coding"}},
	{ID: "social_record", Label: "social_record", Description: "Record social action", SectionID: "social", Profiles: []string{"coding"}},
	{ID: "fleet_agents", Label: "fleet_agents", Description: "List fleet agents", SectionID: "fleet", Profiles: []string{"coding"}},
	{ID: "fleet_tasks", Label: "fleet_tasks", Description: "Coordinate authoritative fleet tasks", SectionID: "fleet", Profiles: []string{"coding"}},
	{ID: "nostr_agent_rpc", Label: "nostr_agent_rpc", Description: "Sync RPC to fleet agent", SectionID: "fleet", Profiles: []string{"coding"}},
	{ID: "nostr_agent_send", Label: "nostr_agent_send", Description: "Async send to fleet agent", SectionID: "fleet", Profiles: []string{"coding"}},
	{ID: "nostr_agent_inbox", Label: "nostr_agent_inbox", Description: "Poll fleet agent replies", SectionID: "fleet", Profiles: []string{"coding"}},
	{ID: "node_invoke", Label: "node_invoke", Description: "Invoke a remote node", SectionID: "nodes", Profiles: []string{}},
	{ID: "node_list", Label: "node_list", Description: "List known nodes", SectionID: "nodes", Profiles: []string{}},
	{ID: "acp_delegate", Label: "acp_delegate", Description: "Delegate ACP task to peer", SectionID: "nodes", Profiles: []string{}},
	{ID: "web_search", Label: "web_search", Description: "Search the web", SectionID: "web", Profiles: []string{}},
	{ID: "web_fetch", Label: "web_fetch", Description: "Fetch web content", SectionID: "web", Profiles: []string{}},
	{ID: "image", Label: "image", Description: "Image understanding", SectionID: "media", Profiles: []string{"coding"}},
	{ID: "tts", Label: "tts", Description: "Text-to-speech conversion", SectionID: "media", Profiles: []string{}},
}

func buildToolCatalogGroups(cfg state.ConfigDoc, registry *agent.ToolRegistry, includePlugins *bool, pm *pluginmanager.GojaPluginManager) []map[string]any {
	sectionTools := map[string][]map[string]any{}
	seen := map[string]struct{}{}
	addCore := func(sectionID, id, label, description string, profiles []string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		entry := map[string]any{
			"id":              id,
			"label":           label,
			"description":     description,
			"source":          "core",
			"defaultProfiles": profiles,
		}
		sectionTools[sectionID] = append(sectionTools[sectionID], entry)
	}
	for _, tool := range coreToolCatalog {
		if tool.RequiresRegistered {
			if registry == nil {
				continue
			}
			if _, ok := registry.Descriptor(tool.ID); !ok {
				continue
			}
		}
		addCore(tool.SectionID, tool.ID, tool.Label, tool.Description, tool.Profiles)
	}
	for _, tool := range coreToolCatalog {
		if tool.ID != "" {
			seen[tool.ID] = struct{}{}
		}
	}
	groups := make([]map[string]any, 0, len(coreToolSections)+4)
	for _, section := range coreToolSections {
		tools := sectionTools[section.ID]
		if len(tools) == 0 {
			continue
		}
		sort.Slice(tools, func(i, j int) bool {
			return fmt.Sprintf("%v", tools[i]["id"]) < fmt.Sprintf("%v", tools[j]["id"])
		})
		groups = append(groups, map[string]any{
			"id":     section.ID,
			"label":  section.Label,
			"source": "core",
			"tools":  tools,
		})
	}
	if includePlugins != nil && !*includePlugins {
		return groups
	}
	for _, group := range buildPluginToolGroups(cfg, seen) {
		groups = append(groups, group)
	}
	// Append live Goja plugin tools (real manifests from loaded VMs).
	if pm != nil {
		for _, group := range pm.CatalogGroups(seen) {
			groups = append(groups, group)
		}
	}
	return groups
}

func buildPluginToolGroups(cfg state.ConfigDoc, seen map[string]struct{}) []map[string]any {
	if cfg.Extra == nil {
		return nil
	}
	rawExt, ok := cfg.Extra["extensions"].(map[string]any)
	if !ok {
		return nil
	}
	rawEntries, ok := rawExt["entries"].(map[string]any)
	if !ok {
		return nil
	}
	pluginIDs := make([]string, 0, len(rawEntries))
	for pluginID := range rawEntries {
		pluginIDs = append(pluginIDs, pluginID)
	}
	sort.Strings(pluginIDs)
	groups := make([]map[string]any, 0, len(pluginIDs))
	for _, pluginID := range pluginIDs {
		rawEntry, ok := rawEntries[pluginID].(map[string]any)
		if !ok {
			continue
		}
		if !extensionEntryAllowed(rawExt, pluginID, rawEntry) {
			continue
		}
		tools := make([]map[string]any, 0)
		switch rawTools := rawEntry["tools"].(type) {
		case []string:
			for _, t := range rawTools {
				trimmed := strings.TrimSpace(t)
				if trimmed == "" {
					continue
				}
				if _, exists := seen[trimmed]; exists {
					continue
				}
				seen[trimmed] = struct{}{}
				tools = append(tools, map[string]any{
					"id":              trimmed,
					"label":           trimmed,
					"description":     "Plugin tool",
					"source":          "plugin",
					"pluginId":        pluginID,
					"defaultProfiles": []string{},
				})
			}
		case []any:
			for _, rawTool := range rawTools {
				switch t := rawTool.(type) {
				case string:
					trimmed := strings.TrimSpace(t)
					if trimmed == "" {
						continue
					}
					if _, exists := seen[trimmed]; exists {
						continue
					}
					seen[trimmed] = struct{}{}
					tools = append(tools, map[string]any{
						"id":              trimmed,
						"label":           trimmed,
						"description":     "Plugin tool",
						"source":          "plugin",
						"pluginId":        pluginID,
						"defaultProfiles": []string{},
					})
				case map[string]any:
					idRaw, ok := t["id"].(string)
					if !ok {
						continue
					}
					id := strings.TrimSpace(idRaw)
					if id == "" {
						continue
					}
					if _, exists := seen[id]; exists {
						continue
					}
					seen[id] = struct{}{}
					label, _ := t["label"].(string)
					label = strings.TrimSpace(label)
					if label == "" {
						label = id
					}
					description, _ := t["description"].(string)
					description = strings.TrimSpace(description)
					if description == "" {
						description = "Plugin tool"
					}
					optional, hasOptional := t["optional"].(bool)
					profiles := getStringSlice(t, "default_profiles")
					if len(profiles) == 0 {
						profiles = getStringSlice(t, "defaultProfiles")
					}
					toolEntry := map[string]any{
						"id":              id,
						"label":           label,
						"description":     description,
						"source":          "plugin",
						"pluginId":        pluginID,
						"defaultProfiles": profiles,
					}
					// Only include optional field when explicitly true to reduce payload size.
					// Omitting the field is semantically equivalent to optional=false.
					if hasOptional && optional {
						toolEntry["optional"] = true
					}
					tools = append(tools, toolEntry)
				}
			}
		}
		if len(tools) == 0 {
			continue
		}
		sort.Slice(tools, func(i, j int) bool {
			return fmt.Sprintf("%v", tools[i]["id"]) < fmt.Sprintf("%v", tools[j]["id"])
		})
		groups = append(groups, map[string]any{
			"id":       "plugin:" + pluginID,
			"label":    pluginID,
			"source":   "plugin",
			"pluginId": pluginID,
			"tools":    tools,
		})
	}
	return groups
}
