package toolbuiltin

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"metiq/internal/agent"
	"metiq/internal/memory"
)

const maxSearchSessions = 128

var SessionSearchDef = agent.ToolDefinition{
	Name:        "session_search",
	Description: "Search indexed user and assistant messages in sessions visible to this turn. Returns bounded excerpts; private and temporary sessions are excluded.",
	Parameters: agent.ToolParameters{Type: "object", Required: []string{"query"}, Properties: map[string]agent.ToolParamProp{
		"query": {Type: "string", Description: "Keywords to find in prior messages."},
		"limit": {Type: "integer", Description: "Maximum results (1–20, default 5)."},
	}},
}

var incognitoSessionKey = regexp.MustCompile(`(?i)^agent:[^:]+:(dashboard|subagent|internal-session-effects):incognito-[^:]*[^\s:]$`)

func IsPrivateSessionSearchKey(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	return incognitoSessionKey.MatchString(key) || strings.HasPrefix(key, "incognito:") || strings.HasPrefix(key, "ephemeral:")
}

type SessionSearchCandidate struct {
	ID                   string
	Incognito, Ephemeral bool
}

// SessionSearchSource separates authorization and index access so the tool can
// enforce eligibility before retrieving any transcript text.
type SessionSearchSource struct {
	Candidates func(context.Context) ([]SessionSearchCandidate, error)
	CanRead    func(context.Context, string) (bool, error)
	Search     func(context.Context, string, string, int) ([]memory.IndexedMemory, error)
}

type sessionSearchResult struct {
	SessionID string `json:"sessionId"`
	EntryID   string `json:"entryId"`
	Role      string `json:"role"`
	Unix      int64  `json:"timestamp"`
	Snippet   string `json:"snippet"`
}

func NewSessionSearchTool(source SessionSearchSource) agent.ToolFunc {
	return func(ctx context.Context, args map[string]any) (string, error) {
		query, _ := args["query"].(string)
		query = strings.TrimSpace(query)
		if query == "" || len(query) > 512 {
			return "", fmt.Errorf("session_search requires a query of 1–512 bytes")
		}
		limit := 5
		switch value := args["limit"].(type) {
		case int:
			limit = value
		case float64:
			limit = int(value)
		}
		limit = min(20, max(1, limit))
		if source.Candidates == nil || source.CanRead == nil || source.Search == nil {
			return "", fmt.Errorf("session search unavailable")
		}
		candidates, err := source.Candidates(ctx)
		if err != nil {
			return "", err
		}
		type rankedHit struct {
			item          memory.IndexedMemory
			rank, matches int
		}
		var hits []rankedHit
		seenSessions, seenHits := map[string]bool{}, map[[2]string]bool{}
		lower := strings.ToLower(query)
		for _, candidate := range candidates[:min(maxSearchSessions, len(candidates))] {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			id := strings.TrimSpace(candidate.ID)
			if id == "" || seenSessions[id] || candidate.Incognito || candidate.Ephemeral || IsPrivateSessionSearchKey(id) {
				continue
			}
			seenSessions[id] = true
			ok, err := source.CanRead(ctx, id)
			if err != nil {
				return "", err
			}
			if !ok {
				continue
			}
			items, err := source.Search(ctx, id, query, 20)
			if err != nil {
				return "", err
			}
			for rank, item := range items[:min(20, len(items))] {
				key := [2]string{id, item.MemoryID}
				if item.SessionID != id || item.MemoryID == "" || seenHits[key] || (item.Role != "user" && item.Role != "assistant") || item.Source != memory.MemorySourceKindTurn {
					continue
				}
				seenHits[key] = true
				hits = append(hits, rankedHit{item: item, rank: rank, matches: strings.Count(strings.ToLower(item.Text), lower)})
			}
		}
		slices.SortFunc(hits, func(a, b rankedHit) int {
			if a.matches != b.matches {
				return b.matches - a.matches
			}
			if a.rank != b.rank {
				return a.rank - b.rank
			}
			if a.item.Unix > b.item.Unix {
				return -1
			}
			if a.item.Unix < b.item.Unix {
				return 1
			}
			if a.item.SessionID != b.item.SessionID {
				return strings.Compare(a.item.SessionID, b.item.SessionID)
			}
			return strings.Compare(a.item.MemoryID, b.item.MemoryID)
		})
		results := make([]sessionSearchResult, 0, min(limit, len(hits)))
		for _, hit := range hits[:min(limit, len(hits))] {
			item := hit.item
			results = append(results, sessionSearchResult{SessionID: item.SessionID, EntryID: item.MemoryID, Role: item.Role, Unix: item.Unix, Snippet: sessionSearchSnippet(item.Text, lower)})
		}
		output, err := json.Marshal(struct {
			Results []sessionSearchResult `json:"results"`
		}{results})
		return string(output), err
	}
}

func sessionSearchSnippet(text, lowerQuery string) string {
	const limit = 240
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	lower := strings.ToLower(text)
	match := strings.Index(lower, lowerQuery)
	start := 0
	if match >= 0 {
		start = min(len(runes)-limit, max(0, utf8.RuneCountInString(lower[:match])-limit/3))
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "…"
	}
	if start+limit < len(runes) {
		suffix = "…"
	}
	return prefix + string(runes[start:start+limit-utf8.RuneCountInString(prefix+suffix)]) + suffix
}
