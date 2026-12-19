package manager

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"metiq/internal/agent"
	"metiq/internal/plugins/lifecycle"
	"metiq/internal/plugins/trust"
	"metiq/internal/store/state"
)

type pluginGeneration struct {
	id         string
	generation uint64
	since      time.Time
	trust      trust.Level
	calls      map[uint64]pluginRetentionCall
}
type pluginRetentionCall struct {
	since   time.Time
	session string
}
type pluginRetentionRef struct {
	ReferenceID  string `json:"referenceId"`
	Kind         string `json:"kind"`
	Reason       string `json:"reason"`
	AcquiredAtMS int64  `json:"acquiredAtMs"`
	AgeMS        int64  `json:"ageMs"`
	Owner        any    `json:"owner"`
	CleanupState string `json:"cleanupState"`
}
type pluginRetention struct {
	InstanceID         string               `json:"instanceId"`
	PluginID           string               `json:"pluginId"`
	Generation         uint64               `json:"generation"`
	AcceptingCalls     bool                 `json:"acceptingCalls"`
	ReplacementPending bool                 `json:"replacementPending"`
	Disposing          bool                 `json:"disposing"`
	Total              int                  `json:"total"`
	Omitted            int                  `json:"omitted"`
	References         []pluginRetentionRef `json:"references"`
	Predecessors       []pluginRetention    `json:"predecessors,omitempty"`
}

// swapRegistry replaces only the manager's dispatch ownership. In-flight calls
// retain their actual instance and can be reported until their release.
func (m *GojaPluginManager) swapRegistry(next map[string]pluginInstance, digests map[string]string, levels map[string]trust.Level) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	for _, g := range m.generations {
		if len(g.calls) > 0 {
			m.retiring[g] = true
		}
	}
	m.generations = make(map[string]*pluginGeneration, len(next))
	now := time.Now()
	for id := range next {
		m.generations[id] = &pluginGeneration{id: id, generation: m.generation, since: now, trust: levels[id], calls: map[uint64]pluginRetentionCall{}}
	}
	m.plugins, m.packageDigests = next, digests
}

func (m *GojaPluginManager) retainCallLocked(ctx context.Context, g *pluginGeneration) func() {
	if g == nil {
		return func() {}
	}
	m.retainedCallSequence++
	ref := m.retainedCallSequence
	session := agent.SessionIDFromContext(ctx)
	if len(session) > 256 {
		session = ""
	}
	g.calls[ref] = pluginRetentionCall{since: time.Now(), session: session}
	if m.generations[g.id] != g {
		m.retiring[g] = true
	}
	return func() {
		m.mu.Lock()
		delete(g.calls, ref)
		if len(g.calls) == 0 {
			delete(m.retiring, g)
		}
		m.mu.Unlock()
	}
}

func snapshotPluginRetention(g *pluginGeneration, active bool, now time.Time) pluginRetention {
	id := fmt.Sprintf("%s:%d", g.id, g.generation)
	r := pluginRetention{InstanceID: id, PluginID: g.id, Generation: g.generation, AcceptingCalls: active, References: make([]pluginRetentionRef, 0)}
	appendRef := func(id, kind, reason string, since time.Time, owner any) {
		r.Total++
		if len(r.References) >= 64 {
			r.Omitted++
			return
		}
		r.References = append(r.References, pluginRetentionRef{ReferenceID: id, Kind: kind, Reason: reason, AcquiredAtMS: since.UnixMilli(), AgeMS: max(0, now.Sub(since).Milliseconds()), Owner: owner, CleanupState: "active"})
	}
	if active {
		appendRef(id+":registry", "custody", "registry-construction", g.since, "unknown")
	}
	keys := make([]uint64, 0, len(g.calls))
	for k := range g.calls {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		call := g.calls[key]
		var owner any = "unknown"
		if call.session != "" {
			owner = map[string]string{"sessionKey": call.session}
		}
		appendRef(fmt.Sprintf("%s:call:%d", id, key), "call", "call", call.since, owner)
	}
	return r
}

// InspectLocal reports installed metadata and the exact source/trust facts
// captured at runtime admission, not values asserting their own trust from a
// package manifest or a mutable install record. No plugin code runs here.
func (m *GojaPluginManager) InspectLocal(cfg state.ConfigDoc, id string, includeRetention bool) (map[string]any, error) {
	lc := lifecycle.NewManager(lifecycle.LifecycleConfig{}, ".")
	// Some configured entries can be invalid for registration. Their persisted
	// records still exist and are inspectable without executing them.
	_ = lc.LoadFromConfig(cfg)
	installed, known := lc.Resolve(id)
	plugin := map[string]any{"id": id, "name": id, "enabled": false, "installed": false}
	var source map[string]any
	if known {
		plugin["enabled"] = installed.State == lifecycle.StateEnabled
		plugin["installed"] = installed.InstallPath != ""
		if s := installed.Manifest.Name; s != "" {
			plugin["name"] = s
		}
		if s := installed.Manifest.Description; s != "" {
			plugin["description"] = s
		}
		if s := installed.Manifest.Version; s != "" {
			plugin["version"] = s
		}
		switch kind := installed.Source.Type; kind {
		case "bundled", "clawhub", "npm", "git", "path", "archive", "marketplace":
			source = map[string]any{"kind": kind}
			if installed.Source.Package != "" {
				source["packageName"] = installed.Source.Package
			}
		}
	}
	declared := map[string][]string{}
	for _, k := range []string{"channels", "providers", "tools", "contracts", "hooks", "mcpServers", "cliCommands", "cliBackends", "skills", "dangerousConfigFlags"} {
		declared[k] = []string{}
	}
	disposition := "review-required"
	reasons := []string{"No verified runtime trust snapshot."}
	var retention any
	if m != nil {
		m.mu.RLock()
		p := m.plugins[id]
		g := m.generations[id]
		if p != nil {
			known = true
			plugin["enabled"], plugin["installed"] = true, true
			mf := p.Manifest()
			if mf.Version != "" {
				plugin["version"] = mf.Version
			}
			if mf.Description != "" {
				plugin["description"] = mf.Description
			}
			for _, t := range mf.Tools {
				declared["tools"] = append(declared["tools"], t.Name)
			}
			if p, ok := p.(capabilityLister); ok {
				for _, cap := range p.Capabilities() {
					declared["providers"] = append(declared["providers"], cap.ID)
				}
			}
			if g != nil {
				if g.trust.IsTrusted() {
					disposition = "clean"
					reasons = []string{"Exact loaded package identity matched operator trust policy at admission."}
				} else {
					reasons = []string{"The loaded package identity was not trusted by operator policy at admission."}
				}
			}
			if digest, ok := strings.CutPrefix(m.packageDigests[id], "sha256:"); ok && source != nil {
				source["integrityKind"], source["integrity"] = "sha256", digest
			}
		}
		if includeRetention {
			now := time.Now()
			var older []pluginRetention
			for prev := range m.retiring {
				if prev.id == id {
					older = append(older, snapshotPluginRetention(prev, false, now))
				}
			}
			sort.Slice(older, func(i, j int) bool { return older[i].Generation < older[j].Generation })
			if g != nil {
				live := snapshotPluginRetention(g, true, now)
				live.Predecessors = older
				retention = live
			} else if len(older) > 0 {
				retention = map[string]any{"predecessors": older}
			}
		}
		m.mu.RUnlock()
	}
	if !known {
		return nil, fmt.Errorf("invalid request: plugin %q not found", id)
	}
	out := map[string]any{
		"ok": true, "plugin": plugin, "declared": declared, "declaredSurfaceStatus": "partial",
		"components": map[string]any{"mapped": []string{}, "skills": []string{}, "mcpServers": []string{}, "commands": []string{}, "hooks": []string{}, "lspServers": []string{}, "unavailable": map[string][]string{"capabilities": {}, "mcpServers": {}, "lspServers": {}}},
		"grants":     map[string]any{"hooks": map[string]any{"allowPromptInjection": map[string]bool{"effective": false}, "allowConversationAccess": map[string]bool{"effective": false}}},
		"trust":      map[string]any{"disposition": disposition, "reasons": reasons},
		"decisions":  []any{},
	}
	if source != nil {
		out["source"] = source
	}
	if includeRetention {
		out["runtimeRetention"] = retention
	}
	return out, nil
}
