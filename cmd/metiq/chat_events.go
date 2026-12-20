package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"metiq/pkg/metiqclient"
)

type terminalHistoryEntry struct {
	ID         string `json:"entry_id"`
	Role, Text string
	Meta       struct {
		RunID     string `json:"run_id"`
		RequestID string `json:"request_event_id"`
		ReplyTo   string `json:"reply_to_event_id"`
		Kind      string `json:"message_kind"`
	}
}

func (t *terminalChat) syncHistory(ctx context.Context) error {
	ctx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	next, err := t.client.ChatHistoryPage(ctx, t.key, t.history, 500)
	if err != nil {
		return err
	}
	var run struct{ RunID string }
	if next.Kind == "delta" && len(next.InFlightRun) == 0 {
		next.InFlightRun = t.history.InFlightRun
	}
	if len(next.InFlightRun) != 0 && json.Unmarshal(next.InFlightRun, &run) != nil {
		return fmt.Errorf("chat.history: invalid in-flight run")
	}
	entries, err := decodeTerminalHistory(next.Messages)
	if err != nil {
		return err
	}
	last := t.lastEntry
	if len(entries) != 0 {
		last = entries[len(entries)-1].ID
	} else if next.Kind != "delta" {
		last = ""
	}
	// Collect pages newest to oldest, then apply them oldest to newest.
	// Preserve the head cursor and don't print anything until paging succeeds.
	pages := [][]terminalHistoryEntry{entries}
	if next.Kind != "delta" && t.lastEntry != "" {
		cursors := make(map[string]bool)
		cursor := next.OlderCursor
		for {
			page := pages[len(pages)-1]
			if i := slices.IndexFunc(page, func(e terminalHistoryEntry) bool { return e.ID == t.lastEntry }); i >= 0 {
				pages[len(pages)-1] = page[i+1:]
				break
			}
			if cursor == "" {
				t.notice("history catch-up incomplete: last-seen entry is not in available history")
				break
			}
			if cursors[cursor] {
				return fmt.Errorf("chat.history: repeated older cursor")
			}
			cursors[cursor] = true
			older, err := t.client.ChatHistoryBefore(ctx, t.key, cursor, 500)
			if err != nil {
				return err
			}
			page, err = decodeTerminalHistory(older.Messages)
			if err != nil {
				return err
			}
			pages = append(pages, page)
			cursor = older.OlderCursor
		}
	}
	slices.Reverse(pages)
	for _, e := range slices.Concat(pages...) {
		if t.seen[e.ID] {
			continue
		}
		t.seen[e.ID] = true
		id := e.Meta.RunID
		if id == "" {
			id = e.Meta.RequestID
		}
		if id == "" {
			id = e.Meta.ReplyTo
		}
		// Keep committed transcript IDs and run terminals as different fences:
		// neither transcript text nor timing is enough to identify a turn.
		if e.Role == "assistant" && e.Text != "" && e.Meta.Kind != "tool_call" {
			previous, live := t.completed[id]
			if !live || strings.TrimSpace(previous) != strings.TrimSpace(e.Text) {
				if t.history != nil || t.replay {
					fmt.Fprintln(t.out, chatSafe(e.Text))
				}
				if id != "" {
					t.completed[id] = e.Text
				}
			}
		}
		if e.Role == "user" && t.tty && (t.history != nil || t.replay) {
			t.notice("you: %s", e.Text)
		}
	}
	next.Messages = nil // the transcript has been projected into the output
	t.history = &next
	t.lastEntry = last
	t.replay = false
	t.active = run.RunID
	if _, done := t.completed[t.active]; done {
		t.active = ""
	}
	return nil
}

func decodeTerminalHistory(messages []json.RawMessage) ([]terminalHistoryEntry, error) {
	entries := make([]terminalHistoryEntry, len(messages))
	for i, raw := range messages {
		if err := json.Unmarshal(raw, &entries[i]); err != nil || entries[i].ID == "" {
			return nil, fmt.Errorf("chat.history: invalid transcript entry")
		}
	}
	return entries, nil
}

func (t *terminalChat) handleEvents(ctx context.Context, ev metiqclient.Event, events <-chan metiqclient.Event, runFailed *error) error {
	history, prompts := false, false
	// Bound the drain so a constant stream can't prevent reads or input.
	for i := 0; i < 32; i++ {
		if !t.client.State().Connected {
			return t.client.State().Err
		}
		switch ev.Name {
		case "chat":
			terminal, err := t.chatEvent(ev)
			history = history || terminal
			if err != nil {
				if !terminal {
					return err
				}
				*runFailed = err
			} else if terminal {
				*runFailed = nil
			}
		case "tool.start", "tool.progress", "tool.result", "tool.error":
			var tool struct {
				Session       string `json:"session_id"`
				Name          string `json:"tool_name"`
				Run           string `json:"run_id"`
				Result, Error string
			}
			if err := json.Unmarshal(ev.Payload, &tool); err != nil {
				return err
			}
			if tool.Session == t.key && (tool.Run == "" || t.active == "" || t.active == tool.Run) {
				t.notice("[%s] %s %s", ev.Name, tool.Name, strings.TrimSpace(tool.Result+" "+tool.Error))
			}
		default:
			prompts = true // prompt pushes invalidate snapshots, never authorize decisions
		}
		if i == 31 {
			break
		}
		select {
		case next, ok := <-events:
			if !ok {
				return t.client.State().Err
			}
			ev = next
			continue
		default:
		}
		break
	}
	if history {
		if err := t.syncHistory(ctx); err != nil {
			return err
		}
	}
	if prompts {
		return t.syncPrompts(ctx)
	}
	return nil
}

func (t *terminalChat) chatEvent(ev metiqclient.Event) (bool, error) {
	msg, err := metiqclient.DecodeChatEvent(ev)
	if err != nil {
		return false, err
	}
	if msg.SessionKey != t.key {
		return false, nil
	}
	switch msg.State {
	case "status", "delta", "final", "aborted", "error":
	default:
		return false, fmt.Errorf("unknown chat state %q", msg.State)
	}
	if _, done := t.completed[msg.RunID]; done || t.active != "" && t.active != msg.RunID {
		return false, nil
	}
	if t.preview.RunID != msg.RunID {
		t.preview = metiqclient.ChatPreview{}
	}
	if !t.preview.Apply(msg) {
		return false, nil
	}
	t.active = msg.RunID
	switch msg.State {
	case "delta":
		marker := "draft +"
		if msg.Replace {
			marker = "draft replace"
		}
		t.notice("[%s] %s", marker, msg.DeltaText)
	case "final", "aborted", "error":
		t.active = ""
		t.preview = metiqclient.ChatPreview{}
		t.completed[msg.RunID] = ""
		if msg.State != "final" {
			t.notice("[%s] %s", msg.State, msg.ErrorMessage)
			return true, fmt.Errorf("chat run %s: %s", msg.RunID, msg.State)
		}
		var reply struct {
			Content []struct{ Type, Text string }
		}
		if len(msg.Message) != 0 {
			if err := json.Unmarshal(msg.Message, &reply); err != nil {
				return false, fmt.Errorf("invalid chat terminal message: %w", err)
			}
		}
		var text strings.Builder
		for _, part := range reply.Content {
			if part.Type == "text" {
				text.WriteString(part.Text)
			}
		}
		if text.Len() != 0 {
			t.completed[msg.RunID] = text.String()
			fmt.Fprintln(t.out, chatSafe(text.String()))
		}
		return true, nil
	}
	return false, nil
}

type chatApproval struct {
	ID, SessionKey, Command string
	AllowedDecisions        []string
}

type chatQuestion struct {
	ID, SessionKey, Status string
	Questions              []chatQuestionItem
}

type chatQuestionItem struct {
	QuestionID, Question string
	Options              []struct{ Label string }
	IsSecret             bool
}

func (t *terminalChat) syncPrompts(ctx context.Context) error {
	if t.allowed("exec.approval.list") {
		raw, err := t.call(ctx, "exec.approval.list", struct{}{})
		if err != nil {
			return err
		}
		var pending []chatApproval
		if err := json.Unmarshal(raw, &pending); err != nil {
			return err
		}
		current := make(map[string]chatApproval)
		for _, a := range pending {
			if a.SessionKey != t.key || a.ID == "" {
				continue
			}
			current[a.ID] = a
			if _, seen := t.approvals[a.ID]; !seen {
				t.notice("[approval %s] %s — /approve %s <%s>", a.ID, a.Command, a.ID, strings.Join(a.AllowedDecisions, "|"))
			}
		}
		t.approvals = current
	}
	if t.allowed("question.list") {
		raw, err := t.call(ctx, "question.list", struct{}{})
		if err != nil {
			return err
		}
		var page struct{ Questions []chatQuestion }
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		current := make(map[string]chatQuestion)
		for _, q := range page.Questions {
			if q.SessionKey != t.key || q.Status != "pending" || q.ID == "" {
				continue
			}
			current[q.ID] = q
			if _, seen := t.questions[q.ID]; seen {
				continue
			}
			for _, item := range q.Questions {
				t.notice("[question %s/%s] %s", q.ID, item.QuestionID, item.Question)
				for _, option := range item.Options {
					t.notice("  %s", option.Label)
				}
			}
			if slices.ContainsFunc(q.Questions, func(item chatQuestionItem) bool { return item.IsSecret }) {
				t.notice("/answer %s (enter answer JSON at the hidden terminal prompt)", q.ID)
			} else {
				t.notice("/answer %s {\"question-id\":[\"answer\"]}", q.ID)
			}
		}
		t.questions = current
	}
	return nil
}

func (t *terminalChat) operatorInput(ctx context.Context, line string) error {
	args := strings.Fields(line)
	method := ""
	params := map[string]any{"sessionKey": t.key}
	switch args[0] {
	case "/approve":
		if len(args) != 3 || !slices.Contains(t.approvals[args[1]].AllowedDecisions, args[2]) {
			return fmt.Errorf("choose an advertised decision for a pending approval in this session")
		}
		method, params = "exec.approval.resolve", map[string]any{"id": args[1], "decision": args[2]}
	case "/answer":
		if len(args) < 2 || t.questions[args[1]].ID == "" {
			return fmt.Errorf("usage: /answer PENDING_ID [JSON_ANSWERS]")
		}
		rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, args[0])), args[1]))
		if slices.ContainsFunc(t.questions[args[1]].Questions, func(item chatQuestionItem) bool { return item.IsSecret }) {
			if rest != "" {
				return fmt.Errorf("do not enter secret answers inline; use /answer %s", args[1])
			}
			if !t.allowed("question.resolve") {
				return fmt.Errorf("question.resolve unavailable (method or scope not granted)")
			}
			if t.readSecret == nil {
				return errChatSecretTTY
			}
			var err error
			rest, err = t.readSecret(ctx)
			if err != nil {
				return err
			}
		}
		var answers map[string][]string
		if err := json.Unmarshal([]byte(rest), &answers); err != nil || answers == nil {
			return fmt.Errorf("answers must be a JSON object mapping question IDs to arrays of strings")
		}
		method, params = "question.resolve", map[string]any{"id": args[1], "answers": map[string]any{"answers": answers}}
	case "/steer":
		text := strings.TrimSpace(strings.TrimPrefix(line, args[0]))
		if text == "" || t.active == "" {
			return fmt.Errorf("usage: /steer TEXT (requires an active run)")
		}
		raw, err := t.call(ctx, "sessions.steerTarget", params)
		if err != nil {
			return err
		}
		var r struct {
			Target struct{ SessionID, RunID string }
		}
		if json.Unmarshal(raw, &r) != nil || r.Target.SessionID == "" || r.Target.RunID != t.active {
			return fmt.Errorf("active run changed; steering was not sent")
		}
		id := rand.Text()
		params["sessionId"], params["runId"], params["message"], params["idempotencyKey"] = r.Target.SessionID, r.Target.RunID, text, id
		t.notice("steering input ID: %s (session ID %s)", id, r.Target.SessionID)
		method = "sessions.steerActive"
	case "/steer-now":
		if len(args) != 3 {
			return fmt.Errorf("usage: /steer-now PHYSICAL_SESSION_ID INPUT_ID")
		}
		method, params["sessionId"], params["runId"] = "chat.steerNow", args[1], args[2]
	case "/pending":
		method = "chat.pendingInputs.own"
		if len(args) == 2 {
			params["inputId"] = args[1]
		} else if len(args) != 1 {
			return fmt.Errorf("usage: /pending [INPUT_ID]")
		}
	case "/dismiss":
		if len(args) < 4 || args[1] != "--confirm" {
			return fmt.Errorf("confirmation required: /dismiss --confirm PHYSICAL_SESSION_ID INPUT_ID...")
		}
		method, params["sessionId"], params["inputIds"] = "chat.pendingInputs.dismiss", args[2], args[3:]
	default:
		return fmt.Errorf("unknown terminal command %q", args[0])
	}
	raw, err := t.call(ctx, method, params)
	if err != nil {
		return err
	}
	if method == "exec.approval.resolve" || method == "question.resolve" {
		return t.syncPrompts(ctx)
	}
	t.notice("%s", raw)
	return nil
}
