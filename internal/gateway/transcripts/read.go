package transcripts

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
)

const maxPage = 1 << 20

type source struct {
	Provider string `json:"providerId"`
	Kind     string `json:"kind"`
	Account  string `json:"accountId,omitempty"`
}

type session struct {
	Selector           string    `json:"selector"`
	ID                 string    `json:"sessionId"`
	Title              string    `json:"title,omitempty"`
	Provider           string    `json:"providerId"`
	ProviderName       string    `json:"providerName"`
	Source             source    `json:"source"`
	Started            time.Time `json:"startedAt"`
	Stopped            time.Time `json:"stoppedAt"`
	Updated            time.Time `json:"updatedAt"`
	LastUtterance      time.Time `json:"lastUtteranceAt"`
	Active             bool      `json:"active"`
	ActiveSubscription bool      `json:"activeSubscription"`
	Count              int       `json:"utteranceCount"`
	Participants       []string  `json:"participants"`
	HasSummary         bool      `json:"hasSummary"`
	SummarySource      string    `json:"summarySource,omitempty"`
	Overview           string    `json:"overview,omitempty"`
	Agent              *string   `json:"agentId"`
}

func (s snapshot) session() session {
	seen := map[string]bool{}
	participants := []string{}
	for _, u := range s.Utterances {
		if !seen[u.Speaker] {
			seen[u.Speaker] = true
			participants = append(participants, u.Speaker)
		}
	}
	out := session{Selector: s.selector(), ID: s.ID, Title: s.Title, Provider: s.Provider.ID, ProviderName: s.Provider.Name,
		Source: source{Provider: s.Provider.ID, Kind: providerKind, Account: s.Account}, Started: s.Started, Stopped: s.Started,
		Updated: s.Started, LastUtterance: s.Started, Count: len(s.Utterances), Participants: participants, HasSummary: s.Summary != nil}
	if s.Agent != "" {
		out.Agent = &s.Agent
	}
	if s.Summary != nil {
		out.SummarySource = s.Summary.Source
		r := []rune(s.Summary.Overview)
		out.Overview = string(r[:min(len(r), 280)])
	}
	return out
}

type page struct {
	Limit  *int    `json:"limit,omitempty"`
	Cursor *string `json:"cursor,omitempty"`
	Query  string  `json:"query,omitempty"`
}

func (p page) valid(max int) bool {
	return (p.Limit == nil || (*p.Limit >= 1 && *p.Limit <= max)) && bounded(p.Query, 256)
}
func (p page) limit(fallback int) int {
	if p.Limit != nil {
		return *p.Limit
	}
	return fallback
}

type listParams struct {
	page
	Provider string     `json:"providerId,omitempty"`
	Account  string     `json:"accountId,omitempty"`
	Agent    string     `json:"agentId,omitempty"`
	After    *time.Time `json:"startedAfter,omitempty"`
	Before   *time.Time `json:"startedBefore,omitempty"`
}

type getParams struct {
	page
	Selector string `json:"selector"`
	Include  bool   `json:"includeUtterances,omitempty"`
}

type exportParams struct {
	Selector string `json:"selector"`
	Format   string `json:"format"`
}

func params(raw json.RawMessage, out any, keys ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	for key, value := range fields {
		if !slices.Contains(keys, key) || string(value) == "null" {
			return false
		}
		if (key == "providerId" || key == "accountId" || key == "agentId") && string(value) == `""` {
			return false
		}
	}
	return decode(raw, out) == nil
}

func invalid(message string) *protocol.ErrorShape {
	return protocol.NewError(protocol.ErrorCodeInvalidRequest, message, nil)
}

func unavailable(message string) *protocol.ErrorShape {
	return protocol.NewError(protocol.ErrorCodeUnavailable, message, nil)
}

// Call is reached only through the gateway's operator-read descriptor gate.
func (a *Archive) Call(method string, raw json.RawMessage) (any, *protocol.ErrorShape) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return nil, invalid("expected transcript params object")
	}
	var result any
	var shape *protocol.ErrorShape
	switch method {
	case methods.MethodTranscriptsList:
		var p listParams
		if !params(raw, &p, "limit", "cursor", "query", "providerId", "accountId", "agentId", "startedAfter", "startedBefore") || !p.valid(200) || !bounded(p.Provider, 128) || !bounded(p.Account, 256) || !bounded(p.Agent, 256) ||
			(p.After != nil && p.Before != nil && !p.Before.After(*p.After)) {
			return nil, invalid("invalid transcript list parameters")
		}
		result, shape = a.list(p)
	case methods.MethodTranscriptsGet:
		var p getParams
		if !params(raw, &p, "selector", "includeUtterances", "limit", "cursor", "query") || !p.valid(100) || !validSelector(p.Selector) {
			return nil, invalid("invalid transcript get parameters")
		}
		result, shape = a.get(p)
	case methods.MethodTranscriptsExport:
		var p exportParams
		if !params(raw, &p, "selector", "format") || !validSelector(p.Selector) || (p.Format != "markdown" && p.Format != "jsonl") {
			return nil, invalid("invalid transcript export parameters")
		}
		return a.export(p)
	case methods.MethodTranscriptsStatus:
		if !params(raw, &struct{}{}) {
			return nil, invalid("invalid transcript status parameters")
		}
		var latest *session
		if len(a.index) > 0 {
			latest = &a.index[0]
		}
		result = map[string]any{"enabled": true, "providers": []ProviderInfo{a.provider}, "configuredSources": []any{}, "active": []any{},
			"latestTranscript": latest, "omitted": map[string]int{"providers": 0, "configuredSources": 0, "active": 0}}
	default:
		return nil, unavailable("transcript method unavailable")
	}
	if shape != nil {
		return nil, shape
	}
	data, err := json.Marshal(result)
	if err != nil || len(data) > maxPage {
		return nil, unavailable("transcript result too large; request a smaller page")
	}
	return result, nil
}

func validSelector(s string) bool { return len(s) > 0 && len(s) <= 512 }

func cursorScope(fields ...any) string {
	data, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func makeCursor(scope, key string) *string {
	out := base64.RawURLEncoding.EncodeToString([]byte(scope + ":" + key))
	return &out
}
func readCursor(scope string, cursor *string) (string, bool) {
	if cursor == nil {
		return "", true
	}
	if len(*cursor) > 1024 {
		return "", false
	}
	data, err := base64.RawURLEncoding.DecodeString(*cursor)
	key, ok := strings.CutPrefix(string(data), scope+":")
	return key, err == nil && ok && key != ""
}

func (a *Archive) list(p listParams) (any, *protocol.ErrorShape) {
	scope := cursorScope("list", p.Provider, p.Account, p.Agent, p.After, p.Before, p.Query)
	after, ok := readCursor(scope, p.Cursor)
	if !ok {
		return nil, invalid("invalid transcript cursor")
	}
	out := []session{}
	var next *string
	q := strings.ToLower(strings.TrimSpace(p.Query))
	for _, s := range a.index {
		if after != "" {
			if after == s.Selector {
				after = ""
			}
			continue
		}
		if (p.Provider != "" && p.Provider != s.Provider) || (p.Account != "" && p.Account != s.Source.Account) ||
			(p.Agent != "" && (s.Agent == nil || p.Agent != *s.Agent)) || (p.After != nil && s.Started.Before(*p.After)) ||
			(p.Before != nil && !s.Started.Before(*p.Before)) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(s.Title+" "+s.Selector), q) {
			if !s.HasSummary {
				continue
			}
			m, shape := a.load(s.Selector)
			if shape != nil {
				return nil, shape
			}
			if !strings.Contains(strings.ToLower(m.Summary.Markdown+" "+m.Summary.Overview), q) {
				continue
			}
		}
		if len(out) == p.limit(50) {
			next = makeCursor(scope, out[len(out)-1].Selector)
			break
		}
		out = append(out, s)
	}
	if after != "" {
		return nil, invalid("invalid transcript cursor")
	}
	return map[string]any{"sessions": out, "nextCursor": next}, nil
}

func (a *Archive) load(selector string) (snapshot, *protocol.ErrorShape) {
	var s snapshot
	err := readJSON(filepath.Join(a.root, archiveName(selector)), &s)
	if errors.Is(err, os.ErrNotExist) {
		return s, invalid("transcript not found")
	}
	if err != nil || s.selector() != selector {
		return s, unavailable("transcript archive read failed")
	}
	return s, nil
}

func (a *Archive) get(p getParams) (any, *protocol.ErrorShape) {
	scope := cursorScope("get", p.Selector, p.Query)
	key, ok := readCursor(scope, p.Cursor)
	after := 0
	if key != "" {
		var err error
		after, err = strconv.Atoi(key)
		ok = ok && err == nil && after > 0
	}
	if !ok {
		return nil, invalid("invalid transcript cursor")
	}
	s, shape := a.load(p.Selector)
	if shape != nil {
		return nil, shape
	}
	out := map[string]any{"session": s.session(), "nextCursor": nil}
	if s.Summary != nil {
		out["summary"] = s.Summary
	}
	if !p.Include {
		return out, nil
	}
	rows := []Utterance{}
	if p.Limit == nil && p.Cursor == nil && p.Query == "" {
		for _, u := range s.Utterances[max(0, len(s.Utterances)-2000):] {
			text := []rune(u.Text)
			u.Text = string(text[:min(len(text), 4000)])
			rows = append(rows, u)
		}
	} else {
		q := strings.ToLower(strings.TrimSpace(p.Query))
		for _, u := range s.Utterances {
			if u.Sequence <= after || !strings.Contains(strings.ToLower(u.Text+" "+u.Speaker), q) {
				continue
			}
			if len(rows) == p.limit(50) {
				out["nextCursor"] = makeCursor(scope, strconv.Itoa(rows[len(rows)-1].Sequence))
				break
			}
			rows = append(rows, u)
		}
	}
	out["utterances"] = rows
	return out, nil
}

func (a *Archive) export(p exportParams) (any, *protocol.ErrorShape) {
	s, shape := a.load(p.Selector)
	if shape != nil {
		return nil, shape
	}
	var body strings.Builder
	extension, mime := "jsonl", "application/x-ndjson;charset=utf-8"
	if p.Format == "markdown" {
		extension, mime = "md", "text/markdown;charset=utf-8"
		if s.Summary != nil {
			fmt.Fprintf(&body, "%s\n\nSummary covers %d saved utterances.\n\n## Full Transcript\n", s.Summary.Markdown, s.Summary.UtteranceCount)
		} else {
			title := s.Title
			if title == "" {
				title = "Transcript"
			}
			fmt.Fprintf(&body, "# %s\n\nSession: %s\nStarted: %s\n\n## Transcript\n", title, s.ID, s.Started.Format(time.RFC3339Nano))
		}
	}
	for _, u := range s.Utterances {
		if p.Format == "markdown" {
			fmt.Fprintf(&body, "- %s: %s\n", u.Speaker, u.Text)
		} else {
			data, err := json.Marshal(u)
			if err != nil {
				return nil, unavailable("transcript export failed")
			}
			body.Write(data)
			body.WriteByte('\n')
		}
		if body.Len() > maxSnapshot {
			return nil, unavailable("transcript export too large")
		}
	}
	digest := sha256.Sum256([]byte(p.Selector))
	return map[string]any{"selector": p.Selector, "filename": fmt.Sprintf("transcript-%s-%x.%s", s.Started.Format(time.DateOnly), digest[:6], extension),
		"mimeType": mime, "encoding": "base64", "data": base64.StdEncoding.EncodeToString([]byte(body.String())), "sizeBytes": body.Len()}, nil
}
