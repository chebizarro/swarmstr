package state

import (
	"context"
	"errors"
	"fmt"

	"metiq/internal/nostr/events"
)

// UsageAttempt contains authoritative accounting for one completed provider
// attempt. Nil counts and prices mean unknown; an explicit zero is valid.
type UsageAttempt struct {
	Ordinal             int    `json:"ordinal"`
	Failed              bool   `json:"failed,omitempty"`
	Model               string `json:"model,omitempty"`
	ProfileID           string `json:"profileId,omitempty"`
	PricingRevision     string `json:"pricingRevision,omitempty"`
	Currency            string `json:"currency,omitempty"`
	CostMicros          *int64 `json:"costMicros,omitempty"`
	InputTokens         *int64 `json:"inputTokens,omitempty"`
	OutputTokens        *int64 `json:"outputTokens,omitempty"`
	CacheReadTokens     *int64 `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens *int64 `json:"cacheCreationTokens,omitempty"`
}

type TerminalUsage struct {
	SessionID  string         `json:"sessionId"`
	TurnID     string         `json:"turnId"`
	Unix       int64          `json:"timestamp"`
	Outcome    string         `json:"outcome,omitempty"`
	StopReason string         `json:"stopReason,omitempty"`
	Attempts   []UsageAttempt `json:"attempts"`
}

// Ledger records use the transcript repository and its codec, but are not
// conversation nodes. Failed turns need not manufacture assistant messages.
const terminalUsageType = "transcript_terminal_usage"

func (r *TranscriptRepository) RecordTerminalUsage(ctx context.Context, record TerminalUsage) error {
	if record.SessionID == "" || record.TurnID == "" {
		return fmt.Errorf("terminal usage requires session and turn identity")
	}
	if len(record.Attempts) == 0 {
		return nil
	}
	address := Address{Kind: events.KindAppData, PubKey: r.author, DTag: "metiq:txusage:" + protectedTagValue(fmt.Sprintf("%d:%s:%s", len(record.SessionID), record.SessionID, record.TurnID))}
	// A daemon owns one repository. Serialize the lookup and initial write so
	// concurrent terminal notifications cannot replace the accepted record.
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := r.store.GetLatestReplaceable(ctx, address); !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := encodeEnvelopePayload(terminalUsageType, record, r.codec)
	if err != nil {
		return err
	}
	_, err = r.store.PutReplaceable(ctx, address, raw, [][]string{{"type", terminalUsageType}, {"session", usageSessionTag(record.SessionID)}})
	return err
}

func usageSessionTag(sessionID string) string {
	return protectedTagValue("terminal-usage:" + sessionID)
}

func (r *TranscriptRepository) ListTerminalUsage(ctx context.Context, sessionID string) ([]TerminalUsage, error) {
	var records []TerminalUsage
	var cursor *EventPageCursor
	seen := map[string]bool{}
	for {
		page, err := r.store.ListByTagForAuthorPage(ctx, events.KindAppData, r.author, "session", usageSessionTag(sessionID), transcriptSessionPageLimit, cursor)
		if err != nil {
			return nil, err
		}
		for _, row := range page.Events {
			if !hasTagValue(row.Tags, "type", terminalUsageType) {
				continue
			}
			var record TerminalUsage
			if err := decodeEnvelopePayload(row.Content, &record, r.codec); err != nil {
				return nil, err
			}
			if record.SessionID == sessionID && !seen[record.TurnID] {
				seen[record.TurnID] = true
				records = append(records, record)
			}
		}
		if page.NextCursor == nil || len(page.Events) == 0 {
			return records, nil
		}
		cursor = page.NextCursor
	}
}
