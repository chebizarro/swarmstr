package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/memory"
)

func runMemoryGraphCommand(command string, args []string) (err error) {
	if command == "link" || command == "entity" {
		if len(args) == 0 || (command == "link" && args[0] != "put" && args[0] != "remove") || (command == "entity" && args[0] != "resolve") {
			return fmt.Errorf("usage: metiq memory link put|remove or metiq memory entity resolve")
		}
		command, args = command+" "+args[0], args[1:]
	}
	fs := flag.NewFlagSet("memory "+command, flag.ContinueOnError)
	remote := fs.Bool("remote", false, "use the daemon gateway instead of the local authority")
	var endpoint, token string
	fs.StringVar(&endpoint, "url", "", "gateway WebSocket URL (implies --remote)")
	fs.StringVar(&endpoint, "ws-url", "", "alias for --url")
	fs.StringVar(&token, "token", "", "gateway token (implies --remote)")
	fs.StringVar(&token, "ws-token", "", "alias for --token")
	bootstrap := fs.String("bootstrap", "", "gateway bootstrap path (implies --remote)")
	configPath := fs.String("config", "", "standalone daemon configuration path")
	dbPath := fs.String("db", "", "standalone SQLite authority path override")
	graphPath := fs.String("graph-path", "", "standalone portable authority path override")
	indexPath := fs.String("index", "", "standalone memory index path for forget guards")
	var proposals bool
	params := map[string]any{}
	str := func(flagName, key, usage string) {
		fs.Func(flagName, usage, func(v string) error { params[key] = strings.TrimSpace(v); return nil })
	}
	number := func(flagName, key, usage string) {
		fs.Func(flagName, usage, func(v string) error {
			n, e := strconv.Atoi(v)
			if e == nil {
				params[key] = n
			}
			return e
		})
	}
	list := func(flagName, key, usage string) {
		fs.Func(flagName, usage, func(v string) error {
			existing, _ := params[key].([]string)
			params[key] = append(existing, strings.Split(v, ",")...)
			return nil
		})
	}
	str("agent-id", "agentId", "agent to select")
	method, scope := methods.MethodMemoryGraphGet, protocol.MethodScopeOperatorRead
	switch command {
	case "graph", "history":
		fs.Func("root", "root kind:ID (record, lineage, or entity)", func(v string) error {
			kind, id, ok := strings.Cut(v, ":")
			if !ok {
				return fmt.Errorf("expected kind:ID")
			}
			params["root"] = methods.MemoryGraphRef{Kind: kind, ID: id}
			return nil
		})
		number("limit", "limit", "remote page size (all pages are read on one connection)")
		if command == "history" {
			params["history"] = true
		} else {
			number("depth", "depth", "traversal depth (1–3)")
			list("scope", "scopes", "scope filter (repeatable or comma-separated)")
			list("type", "types", "record type filter (repeatable or comma-separated)")
			list("tag", "tags", "required tag (repeatable or comma-separated)")
			list("link-type", "linkTypes", "link type filter (repeatable or comma-separated)")
			fs.BoolVar(&proposals, "include-proposed", false, "include proposals (admin only)")
		}
	case "link put":
		method, scope = methods.MethodMemoryLinkPut, protocol.MethodScopeOperatorAdmin
		str("id", "id", "link ID to revise (omit to create)")
		str("expected-revision", "expectedRevision", "current link revision for compare-and-set")
		str("source-id", "sourceId", "source lineage ID on creation")
		str("target-id", "targetId", "target lineage ID on creation")
		str("type", "type", "link type on creation")
		str("valid-from", "validFrom", "RFC3339 validity start")
		str("valid-until", "validUntil", "RFC3339 validity end")
		str("review", "review", "active or rejected, only for proposals")
		fs.Func("confidence", "link confidence from 0 to 1", func(v string) error {
			n, e := strconv.ParseFloat(v, 64)
			if e == nil {
				params["confidence"] = n
			}
			return e
		})
	case "link remove":
		method, scope = methods.MethodMemoryLinkRemove, protocol.MethodScopeOperatorAdmin
		str("id", "id", "link ID")
		str("expected-revision", "expectedRevision", "current link revision for compare-and-set")
	case "entity resolve":
		method, scope = methods.MethodMemoryEntityResolve, protocol.MethodScopeOperatorAdmin
		str("operation", "operation", "merge, split, or undo")
		str("target-entity-id", "targetEntityId", "target entity for merge")
		str("decision-id", "decisionId", "decision to undo")
		fs.Func("assignment", "mention ID=expected assignment revision (repeatable)", func(v string) error {
			id, revision, ok := strings.Cut(v, "=")
			if !ok {
				return fmt.Errorf("expected mention ID=revision")
			}
			existing, _ := params["assignments"].([]methods.MemoryAssignmentSelector)
			params["assignments"] = append(existing, methods.MemoryAssignmentSelector{MentionID: id, ExpectedRevision: revision})
			return nil
		})
	default:
		return fmt.Errorf("unknown memory graph command %q", command)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected memory %s arguments", command)
	}
	if proposals {
		scope = protocol.MethodScopeOperatorAdmin
		params["includeProposed"] = true
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	var req any
	switch method {
	case methods.MethodMemoryGraphGet:
		req, err = methods.DecodeMemoryGraphParams(raw)
	case methods.MethodMemoryLinkPut:
		req, err = methods.DecodeMemoryLinkPutParams(raw)
	case methods.MethodMemoryLinkRemove:
		req, err = methods.DecodeMemoryLinkRemoveParams(raw)
	case methods.MethodMemoryEntityResolve:
		req, err = methods.DecodeMemoryEntityResolveParams(raw)
	}
	if err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "url", "ws-url", "token", "ws-token", "bootstrap":
			*remote = true
		}
	})
	ctx := context.Background()
	if *remote {
		if *dbPath != "" || *graphPath != "" || *indexPath != "" || *configPath != "" {
			return fmt.Errorf("standalone paths cannot be combined with remote mode")
		}
		url, credential, err := resolveGatewayWSURL(endpoint, token, *bootstrap)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if q, ok := req.(methods.MemoryGraphRequest); ok {
			page, err := readRemoteMemoryGraph(ctx, url, credential, scope, q)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(page)
		}
		result, err := gatewayWSCall(ctx, url, credential, method, req, scope)
		if err != nil {
			return err
		}
		fmt.Println(string(result))
		return nil
	}
	if _, ok := params["limit"]; ok {
		return fmt.Errorf("--limit is a remote page-size option")
	}
	cfg, err := loadConfigForCLI(*configPath)
	if err != nil && (*configPath != "" || !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	extra, _ := cfg.Extra["memory"].(map[string]any)
	name, _ := extra["backend"].(string)
	standalonePath := func(override, key string) string {
		if override != "" {
			return override
		}
		p, _ := extra[key].(string)
		return strings.TrimSpace(p)
	}
	if *dbPath != "" && *graphPath != "" {
		return fmt.Errorf("choose one of --db and --graph-path")
	}
	if *dbPath != "" {
		name = "sqlite"
	} else if *graphPath != "" {
		name = "json-fts"
	}
	store, closeStore, err := memory.OpenStandaloneGraph(ctx, name, standalonePath(*dbPath, "path"), standalonePath(*graphPath, "graph_path"), *indexPath, method != methods.MethodMemoryGraphGet)
	if err != nil {
		if errors.Is(err, memory.ErrAuthorityLocked) {
			return fmt.Errorf("%w; use --remote to edit through the daemon", err)
		}
		return err
	}
	defer func() { err = errors.Join(err, closeStore()) }()
	agentID, _ := params["agentId"].(string)
	var agents []string
	for _, a := range cfg.Agents {
		if id := strings.TrimSpace(a.ID); id != "" {
			agents = append(agents, id)
		}
	}
	if len(agents) == 0 {
		agents = []string{"main"}
	}
	access := memory.NewStandaloneMemoryAccess(agentID, agents)
	actor := memory.GraphActor{ID: "operator:local-cli", AgentID: agentID, Admin: true}
	var result any
	switch r := req.(type) {
	case methods.MemoryGraphRequest:
		p, err := memory.ReadMemoryGraph(ctx, store, r.GraphQuery(), access)
		if err != nil {
			return err
		}
		if err := memory.RevalidateMemoryGraph(ctx, store, p.Snapshot, access); err != nil {
			return err
		}
		result = methods.ProjectMemoryGraph(p)
	case methods.MemoryLinkPutRequest:
		e, err := memory.EditMemoryLink(ctx, store, access, actor, r.GraphEdit())
		if err != nil {
			return err
		}
		result = methods.MemoryLinkPutResult{Edge: methods.ProjectMemoryGraphEdge(e)}
	case methods.MemoryLinkRemoveRequest:
		e, err := memory.EditMemoryLink(ctx, store, access, actor, r.GraphEdit())
		if err != nil {
			return err
		}
		result = methods.MemoryLinkRemoveResult{ID: e.Revision.LinkID, Revision: e.Revision.RevisionID, Removed: true}
	case methods.MemoryEntityResolveRequest:
		d, id, err := memory.EditMemoryEntity(ctx, store, access, actor, r.GraphEdit())
		if err != nil {
			return err
		}
		result = methods.MemoryEntityResolveResult{DecisionID: d.ID, Changed: len(d.Changes), EntityID: id}
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func readRemoteMemoryGraph(ctx context.Context, url, credential, scope string, q methods.MemoryGraphRequest) (methods.MemoryGraphResult, error) {
	var out methods.MemoryGraphResult
	client, err := dialGatewayWS(ctx, url, credential, scope)
	if err != nil {
		return out, err
	}
	defer client.Close()
	out.Nodes = []methods.MemoryGraphNode{}
	out.Edges = []methods.MemoryGraphEdge{}
	seen := map[methods.MemoryGraphRef]bool{}
	cursors := map[string]bool{}
	for {
		raw, err := json.Marshal(q)
		if err != nil {
			return out, err
		}
		result, err := client.Call(ctx, methods.MethodMemoryGraphGet, raw)
		if err != nil {
			return out, err
		}
		var page methods.MemoryGraphResult
		if err := json.Unmarshal(result, &page); err != nil {
			return out, err
		}
		for _, n := range page.Nodes {
			if !seen[n.MemoryGraphRef] {
				seen[n.MemoryGraphRef] = true
				out.Nodes = append(out.Nodes, n)
			}
		}
		out.Edges = append(out.Edges, page.Edges...)
		out.Truncated = out.Truncated || page.Truncated
		if len(out.Edges)+len(out.Nodes) > 2000 || cursors[page.NextCursor] || (page.NextCursor != "" && len(cursors) >= 1999) {
			return out, fmt.Errorf("invalid memory graph pagination from gateway")
		}
		if page.NextCursor == "" {
			return out, nil
		}
		cursors[page.NextCursor] = true
		q.Cursor = &page.NextCursor
	}
}
