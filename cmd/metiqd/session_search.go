package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"metiq/internal/agent"
	"metiq/internal/agent/toolbuiltin"
	gatewayprotocol "metiq/internal/gateway/protocol"
	"metiq/internal/gateway/sessioncoord"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/memory"
	"metiq/internal/store/state"
	"metiq/internal/workspace"
)

func newSessionSearchHandler(cfg *runtimeConfigStore, docs *state.DocsRepository, sessions *state.SessionStore, transcripts *state.TranscriptRepository, index memory.Store) agent.ToolFunc {
	return func(ctx context.Context, args map[string]any) (string, error) {
		scope := agent.MemoryScopeFromContext(ctx)
		lifecycle, _ := agent.ToolLifecycleFromContext(ctx)
		current := strings.TrimSpace(lifecycle.SessionID)
		if current == "" {
			current = strings.TrimSpace(scope.SessionID)
		}
		if scope.SessionID != "" && current != scope.SessionID {
			// A delegated tool call cannot inherit a different turn's scope.
			return `{"results":[]}`, nil
		}
		if current == "" || cfg == nil || docs == nil || sessions == nil || transcripts == nil || index == nil {
			return `{"results":[]}`, nil
		}
		principal, hasPrincipal := gatewayws.PrincipalFromContext(ctx)
		if hasPrincipal && !principal.Authenticated {
			return `{"results":[]}`, nil
		}
		principal.Subject = strings.TrimSpace(principal.Subject)
		cross := principal.Subject != "" && (!principal.ScopesEnforced || slices.Contains(principal.Scopes, gatewayprotocol.MethodScopeOperatorRead) || slices.Contains(principal.Scopes, gatewayprotocol.MethodScopeOperatorAdmin)) && state.NormalizeAgentMemoryScope(scope.Scope) != state.AgentMemoryScopeLocal
		config := cfg.Get()
		scoped := memory.ScopedContextFromAgent(scope)
		activeEntry, hasActive := sessions.Get(current)
		activeRoot := ""
		if cross && hasActive && activeEntry.AgentID != "" && activeEntry.MemoryScope != state.AgentMemoryScopeLocal {
			activeRoot = canonicalSessionSearchWorkspace(config, activeEntry)
		}
		cross = cross && activeRoot != ""
		candidate := func(doc state.SessionDoc) toolbuiltin.SessionSearchCandidate {
			return toolbuiltin.SessionSearchCandidate{ID: doc.SessionID, Incognito: boolFromAny(doc.Meta["incognito"]), Ephemeral: boolFromAny(doc.Meta["ephemeral"])}
		}
		currentDoc, err := docs.GetSession(ctx, current)
		if errors.Is(err, state.ErrNotFound) {
			return `{"results":[]}`, nil
		}
		if err != nil {
			return "", err
		}
		currentCandidate := candidate(currentDoc)
		if currentDoc.SessionID != current || currentCandidate.Incognito || currentCandidate.Ephemeral || toolbuiltin.IsPrivateSessionSearchKey(current) {
			return `{"results":[]}`, nil
		}
		// The tool result enters the destination conversation. An authorized
		// viewer of the source cannot move that text into a shared audience.
		if cross {
			sharing, err := docs.GetSessionSharing(ctx, current)
			if err != nil && !errors.Is(err, state.ErrNotFound) {
				return "", err
			}
			cross = err == nil && sharing.Visibility == sessioncoord.VisibilityDraft && sharing.OwnerSubject == principal.Subject
		}
		return toolbuiltin.NewSessionSearchTool(toolbuiltin.SessionSearchSource{
			Candidates: func(ctx context.Context) ([]toolbuiltin.SessionSearchCandidate, error) {
				out := []toolbuiltin.SessionSearchCandidate{currentCandidate}
				if !cross {
					return out, nil
				}
				entries, err := docs.ListSessions(ctx, 128)
				if err != nil {
					return nil, err
				}
				for _, doc := range entries {
					if doc.SessionID != current {
						out = append(out, candidate(doc))
					}
				}
				return out, nil
			},
			CanRead: func(ctx context.Context, key string) (bool, error) {
				if memory.SessionForgotten(index, key) {
					return false, nil
				}
				if key != current {
					entry, ok := sessions.Get(key)
					if !cross || !ok || entry.AgentID != activeEntry.AgentID || entry.MemoryScope == state.AgentMemoryScopeLocal || canonicalSessionSearchWorkspace(config, entry) != activeRoot {
						return false, nil
					}
				}
				return mayReadSessionSearchAudience(ctx, docs, key, current, principal.Subject)
			},
			Search: func(ctx context.Context, key, query string, limit int) ([]memory.IndexedMemory, error) {
				hits := memory.SearchSessionDocs(ctx, index, key, query, limit)
				if len(hits) == 0 {
					return nil, ctx.Err()
				}
				entries, err := transcripts.ListSessionAll(ctx, key)
				if err != nil {
					return nil, err
				}
				live := make(map[string]state.TranscriptEntryDoc, len(entries))
				for _, entry := range entries {
					if entry.SessionID == key && !entry.Deleted && (entry.Role == "user" || entry.Role == "assistant") {
						live[entry.EntryID] = entry
					}
				}
				out := make([]memory.IndexedMemory, 0, len(hits))
				for _, hit := range hits {
					if hit.SessionID != key || !memory.MatchScope(hit, scoped) || hit.SupersededBy != "" || hit.InvalidatedAt != 0 || (hit.ExpiresAt > 0 && hit.ExpiresAt <= time.Now().Unix()) {
						continue
					}
					entryID := ""
					if records, ok := index.(interface {
						GetMemoryRecord(context.Context, string) (memory.MemoryRecord, bool, error)
					}); ok {
						rec, found, err := records.GetMemoryRecord(ctx, hit.MemoryID)
						if err != nil {
							return nil, err
						}
						if !found || rec.Source.SessionID != key || rec.DeletedAt != nil || rec.SupersededBy != "" || (rec.ValidUntil != nil && !rec.ValidUntil.After(time.Now())) {
							continue
						}
						entryID = strings.TrimSpace(rec.Source.Ref)
					}
					if entryID == "" {
						// Older indexes only preserve the deterministic ID from
						// ExtractFromTurnWithProvenance, not its SourceRef field.
						raw, ok := strings.CutPrefix(hit.MemoryID, key+":")
						if !ok {
							continue
						}
						entryID, ok = strings.CutSuffix(raw, ":"+strconv.FormatInt(hit.Unix, 10))
						if !ok {
							continue
						}
					}
					entry, ok := live[entryID]
					if !ok || entry.Role != hit.Role {
						continue
					}
					hit.MemoryID, hit.Text, hit.Unix = entry.EntryID, entry.Text, entry.Unix
					out = append(out, hit)
				}
				return out, ctx.Err()
			},
		})(ctx, args)
	}
}

func canonicalSessionSearchWorkspace(cfg state.ConfigDoc, entry state.SessionEntry) string {
	root := workspace.ResolveSessionWorkspaceDir(cfg, entry)
	if root == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	root, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return ""
	}
	return root
}

func mayReadSessionSearchAudience(ctx context.Context, docs *state.DocsRepository, key, current, subject string) (bool, error) {
	doc, err := docs.GetSession(ctx, key)
	if errors.Is(err, state.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if doc.SessionID != key || boolFromAny(doc.Meta["incognito"]) || boolFromAny(doc.Meta["ephemeral"]) {
		return false, nil
	}
	if subject == "" {
		return key == current, nil
	}
	sharing, err := docs.GetSessionSharing(ctx, key)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return false, err
	}
	owner := strings.TrimSpace(sharing.OwnerSubject)
	if owner == "" {
		placement, err := docs.GetSessionPlacement(ctx, key)
		if err != nil && !errors.Is(err, state.ErrNotFound) {
			return false, err
		}
		owner = strings.TrimSpace(placement.OwnerSubject)
	}
	if owner == "" {
		owner = strings.TrimSpace(doc.PeerPubKey)
	}
	if owner == subject {
		return true, nil
	}
	if sharing.Visibility == sessioncoord.VisibilityDraft || (sharing.Visibility == "" && doc.Meta["visibility"] == sessioncoord.VisibilityDraft) {
		return false, nil
	}
	if sharing.HasMember(subject) {
		return true, nil
	}
	// Missing ownership may be legacy current-session state; it is never
	// evidence of cross-session visibility. Admin scope alone grants no fallback.
	return key == current && owner == "", nil
}
