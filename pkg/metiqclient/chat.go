package metiqclient

import (
	"context"
	"encoding/json"
	"fmt"
)

// ChatEvent is the chat push payload. Fields specific to newer servers or
// particular states are optional. Phase is the phase of a status event.
type ChatEvent struct {
	SessionKey, RunID, State, DeltaText string
	Seq                                 int64
	Replace                             bool
	Message                             json.RawMessage
	Yielded                             *bool
	ErrorKind, ErrorMessage, Phase      string
	Attempt, MaxAttempts                *int
	Reason                              string
	RetryAt                             *int64
	LocalModelMayStillBeFinishing       *bool
}

func DecodeChatEvent(event Event) (ChatEvent, error) {
	var chat ChatEvent
	if event.Name != "chat" {
		return chat, fmt.Errorf("expected chat event, got %q", event.Name)
	}
	var wire struct {
		*ChatEvent
		Retry *struct {
			Attempt, MaxAttempts *int
			Reason               string
			RetryAt              *int64
		}
	}
	wire.ChatEvent = &chat
	if err := json.Unmarshal(event.Payload, &wire); err != nil {
		return chat, fmt.Errorf("decode chat event: %w", err)
	}
	if r := wire.Retry; r != nil {
		chat.Attempt, chat.MaxAttempts, chat.Reason, chat.RetryAt = r.Attempt, r.MaxAttempts, r.Reason, r.RetryAt
	}
	if chat.SessionKey == "" || chat.RunID == "" || chat.State == "" {
		return chat, fmt.Errorf("incomplete chat event")
	}
	return chat, nil
}

// ChatPreview is provisional UI state for one (sessionKey, runId) pair. Keep
// previews separate from authoritative history. The zero value accepts its
// first event's pair; subsequent Apply calls must be for that same run.
type ChatPreview struct {
	SessionKey, RunID string
	Text              string
	Last              ChatEvent
	Terminal          bool
	Interrupted       bool
}

// Apply accepts monotonic sequences (gaps represent coalescing), applies
// replacement deltas and preserves the first terminal event. Interrupted
// previews remain frozen until the caller reconciles them with chat history.
func (p *ChatPreview) Apply(event ChatEvent) bool {
	if p.Interrupted || p.Terminal || event.SessionKey == "" || event.RunID == "" {
		return false
	}
	if p.RunID != "" && (p.SessionKey != event.SessionKey || p.RunID != event.RunID || event.Seq <= p.Last.Seq) {
		return false
	}
	p.SessionKey, p.RunID = event.SessionKey, event.RunID
	p.Last = event
	switch event.State {
	case "delta":
		if event.Replace {
			p.Text = event.DeltaText
		} else {
			p.Text += event.DeltaText
		}
	case "final", "aborted", "error":
		p.Terminal = true
	}
	return true
}

// Interrupt labels unconfirmed output after loss of its generation. It does
// not infer success from the existence of preview text.
func (p *ChatPreview) Interrupt() {
	if !p.Terminal && p.RunID != "" {
		p.Interrupted = true
	}
}

// ChatHistory describes an authoritative full snapshot or a server delta.
// Preserve the cursor and state revision together, and only for this session.
type ChatHistory struct {
	Kind, SessionKey, DeltaCursor string
	OlderCursor                   string
	Messages                      []json.RawMessage
	StateRevision                 json.RawMessage
	PendingInputs, InFlightRun    json.RawMessage
	Activity                      json.RawMessage
}

// ChatHistory fetches the read model. On reconnect, first resubscribe and
// buffer events. Pass the previous snapshot from the same peer/session to
// request a delta when advertised; otherwise this fetches a full snapshot.
// Callers apply a delta to their previous snapshot, or replace it on a full
// reply, before reconciling buffered events and interrupted previews.
func (c *Client) ChatHistory(ctx context.Context, sessionKey string, previous *ChatHistory) (ChatHistory, error) {
	return c.ChatHistoryPage(ctx, sessionKey, previous, 0)
}

// ChatHistoryPage uses an explicit history window; zero uses the server default.
func (c *Client) ChatHistoryPage(ctx context.Context, sessionKey string, previous *ChatHistory, limit int) (ChatHistory, error) {
	return c.chatHistoryPage(ctx, sessionKey, previous, limit, "")
}

// ChatHistoryBefore reads the older page indicated by a full reply's OlderCursor.
// Keep the latest reply, not an older page, as the base for future deltas.
func (c *Client) ChatHistoryBefore(ctx context.Context, sessionKey, olderCursor string, limit int) (ChatHistory, error) {
	if olderCursor == "" {
		return ChatHistory{}, fmt.Errorf("chat.history: older cursor required")
	}
	return c.chatHistoryPage(ctx, sessionKey, nil, limit, olderCursor)
}

func (c *Client) chatHistoryPage(ctx context.Context, sessionKey string, previous *ChatHistory, limit int, before string) (ChatHistory, error) {
	if sessionKey == "" {
		return ChatHistory{}, fmt.Errorf("chat.history: session key required")
	}
	params := struct {
		SessionKey   string          `json:"sessionKey"`
		Limit        int             `json:"limit,omitempty"`
		Cursor       string          `json:"cursor,omitempty"`
		BeforeCursor string          `json:"beforeCursor,omitempty"`
		KnownState   json.RawMessage `json:"knownState,omitempty"`
	}{SessionKey: sessionKey, Limit: limit, BeforeCursor: before}
	if c.features.ChatHistoryDelta && previous != nil && previous.SessionKey == sessionKey {
		params.Cursor, params.KnownState = previous.DeltaCursor, previous.StateRevision
	}
	var result ChatHistory
	raw, err := json.Marshal(params)
	if err != nil {
		return result, err
	}
	payload, err := c.Call(ctx, "chat.history", raw)
	if err != nil {
		return result, err
	}
	var decoded struct {
		ChatHistory
		Entries []json.RawMessage // legacy Metiq full snapshot
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return result, fmt.Errorf("chat.history: decode result: %w", err)
	}
	result = decoded.ChatHistory
	if result.Messages == nil {
		result.Messages = decoded.Entries
	}
	if result.Kind == "delta" && (params.Cursor == "" || result.DeltaCursor == "") {
		return ChatHistory{}, fmt.Errorf("chat.history: %w: delta without a cursor", ErrProtocol)
	}
	if before != "" && (result.Kind != "full" || len(result.Messages) == 0) {
		return ChatHistory{}, fmt.Errorf("chat.history: %w: invalid older page", ErrProtocol)
	}
	result.SessionKey = sessionKey
	return result, nil
}
