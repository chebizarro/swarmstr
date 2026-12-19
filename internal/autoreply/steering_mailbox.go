package autoreply

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// SteeringPriority controls drain ordering for active-run steering input.
type SteeringPriority string

const (
	// SteeringPriorityNormal is ordinary same-run steering input.
	SteeringPriorityNormal SteeringPriority = "normal"
	// SteeringPriorityUrgent is input that should be injected before normal steering
	// at the next safe model boundary.
	SteeringPriorityUrgent SteeringPriority = "urgent"
)

// SteeringMessage is additional user input staged for injection into an active
// agent run at the next safe model boundary.
type SteeringMessage struct {
	// Text is the message text to inject into the active run.
	Text string
	// EventID is the inbound event identifier used for dedupe.
	EventID string
	// SenderID is the sender's identifier (pubkey, Slack user ID, etc.).
	SenderID string
	// ChannelID is the channel/conversation identifier for channel-sourced input.
	ChannelID string
	// ThreadID is the thread identifier for threaded channel input.
	ThreadID string
	// AgentID is an optional per-turn agent override preserved for residual fallback.
	AgentID string
	// ToolProfile is an optional per-turn tool profile override preserved for residual fallback.
	ToolProfile string
	// EnabledTools is an optional per-turn tool allowlist override preserved for residual fallback.
	EnabledTools []string
	// CreatedAt is the original inbound event timestamp (unix seconds).
	CreatedAt int64
	// EnqueuedAt is when the item was added to the mailbox.
	EnqueuedAt time.Time
	// Source identifies where the steering input came from, e.g. "dm" or "channel".
	Source string
	// Priority controls drain ordering. Empty priority is treated as normal.
	Priority SteeringPriority
	// SummaryLine is a brief description used when the item is dropped under
	// QueueDropSummarize policy.
	SummaryLine string
}

// SteeringMailboxStats exposes deterministic in-memory accounting for mailbox
// outcomes.
type SteeringMailboxStats struct {
	Enqueued int
	Drained  int
	Deduped  int
	Dropped  int
}

// SteeringMailboxEnqueueOutcome describes the result of a single enqueue while
// the mailbox lock was held. Daemon metrics use this instead of comparing Stats
// snapshots, which can race with concurrent enqueues on the same session.
type SteeringMailboxEnqueueOutcome struct {
	Accepted   bool
	Deduped    bool
	Dropped    int
	Overflowed bool
}

// SteeringMailbox is a per-session active-run mailbox for messages that arrive
// while the agent is already working. Active loops should drain it
// non-blockingly at safe model boundaries.
type SteeringMailbox struct {
	mu           sync.Mutex
	items        []SteeringMessage
	droppedLines []string
	cap          int
	dropPolicy   QueueDropPolicy
	recentIDs    map[string]time.Time
	seenTTL      time.Duration
	stats        SteeringMailboxStats
}

// NewSteeringMailbox creates a mailbox with the given capacity and drop policy.
// cap <= 0 means unlimited (not recommended for production).
func NewSteeringMailbox(cap int, policy QueueDropPolicy) *SteeringMailbox {
	if policy == "" {
		policy = QueueDropSummarize
	}
	return &SteeringMailbox{
		cap:        cap,
		dropPolicy: policy,
		recentIDs:  make(map[string]time.Time),
		seenTTL:    10 * time.Minute,
	}
}

// Enqueue adds a steering message to the mailbox. Returns true if accepted,
// false when the message was deduped or dropped by capacity policy.
func (m *SteeringMailbox) Enqueue(msg SteeringMessage) bool {
	return m.EnqueueWithOutcome(msg).Accepted
}

// EnqueueWithOutcome adds a steering message and returns the exact outcome for
// this operation.
func (m *SteeringMailbox) EnqueueWithOutcome(msg SteeringMessage) SteeringMailboxEnqueueOutcome {
	m.mu.Lock()
	defer m.mu.Unlock()

	outcome := SteeringMailboxEnqueueOutcome{}
	now := time.Now()
	m.pruneRecentIDs(now)
	if msg.EventID != "" {
		for _, item := range m.items {
			if item.EventID != "" && item.EventID == msg.EventID {
				m.stats.Deduped++
				outcome.Deduped = true
				return outcome
			}
		}
		if seenAt, ok := m.recentIDs[msg.EventID]; ok && now.Sub(seenAt) <= m.seenTTL {
			m.stats.Deduped++
			outcome.Deduped = true
			return outcome
		}
	}

	if m.cap > 0 && len(m.items) >= m.cap {
		outcome.Overflowed = true
		switch m.dropPolicy {
		case QueueDropNewest:
			m.stats.Dropped++
			outcome.Dropped++
			return outcome
		case QueueDropOldest:
			if len(m.items) > 0 {
				m.items = m.items[1:]
				m.stats.Dropped++
				outcome.Dropped++
			}
		default: // QueueDropSummarize
			if len(m.items) > 0 {
				oldest := m.items[0]
				m.items = m.items[1:]
				line := oldest.SummaryLine
				if line == "" {
					line = truncate(oldest.Text, 80)
				}
				m.droppedLines = append(m.droppedLines, line)
				if len(m.droppedLines) > maxDroppedLines {
					m.droppedLines = m.droppedLines[len(m.droppedLines)-maxDroppedLines:]
				}
				m.stats.Dropped++
				outcome.Dropped++
			}
		}
	}

	if msg.Priority == "" {
		msg.Priority = SteeringPriorityNormal
	}
	if msg.SummaryLine == "" {
		msg.SummaryLine = truncate(msg.Text, 80)
	}
	msg.EnqueuedAt = now
	m.items = append(m.items, msg)
	if msg.EventID != "" {
		m.recentIDs[msg.EventID] = now
	}
	m.stats.Enqueued++
	outcome.Accepted = true
	return outcome
}

// Drain returns and removes all staged steering messages. Items are ordered by
// priority, then event creation time, then enqueue time. If dropped items exist,
// their summaries are prepended to the first drained item's text as a steering
// header. Drain is non-blocking and returns nil when the mailbox is empty.
func (m *SteeringMailbox) Drain() []SteeringMessage {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.items) == 0 {
		return nil
	}

	items := append([]SteeringMessage(nil), m.items...)
	dropped := append([]string(nil), m.droppedLines...)
	m.items = nil
	m.droppedLines = nil

	sort.SliceStable(items, func(i, j int) bool {
		pi, pj := steeringPriorityRank(items[i].Priority), steeringPriorityRank(items[j].Priority)
		if pi != pj {
			return pi < pj
		}
		if items[i].CreatedAt != items[j].CreatedAt {
			return items[i].CreatedAt < items[j].CreatedAt
		}
		return items[i].EnqueuedAt.Before(items[j].EnqueuedAt)
	})

	if len(dropped) > 0 {
		summary := "[Some steering messages were dropped while agent was busy]\n" + strings.Join(dropped, "\n")
		items[0].Text = summary + "\n\n" + items[0].Text
	}
	m.stats.Drained += len(items)
	return items
}

// RestoreDrained returns previously drained, already-accepted steering items
// to the mailbox. It intentionally bypasses recent event-id dedupe because
// Drain records IDs in the recent set; using Enqueue would reject the same
// accepted input on a turn failure. Capacity/drop policy is also bypassed so an
// accepted item is not lost while being restored for retry.
func (m *SteeringMailbox) RestoreDrained(items []SteeringMessage) int {
	if len(items) == 0 {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	m.pruneRecentIDs(now)
	existingIDs := make(map[string]struct{}, len(m.items))
	for _, item := range m.items {
		if item.EventID != "" {
			existingIDs[item.EventID] = struct{}{}
		}
	}

	restored := 0
	for _, item := range items {
		if item.EventID != "" {
			if _, exists := existingIDs[item.EventID]; exists {
				continue
			}
		}
		if item.Priority == "" {
			item.Priority = SteeringPriorityNormal
		}
		if item.SummaryLine == "" {
			item.SummaryLine = truncate(item.Text, 80)
		}
		if item.EnqueuedAt.IsZero() {
			item.EnqueuedAt = now
		}
		m.items = append(m.items, item)
		if item.EventID != "" {
			m.recentIDs[item.EventID] = now
			existingIDs[item.EventID] = struct{}{}
		}
		restored++
	}
	return restored
}

// Clear removes currently staged steering messages and dropped summaries while
// preserving recent event IDs for dedupe during the TTL window.
func (m *SteeringMailbox) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = nil
	m.droppedLines = nil
}

// Configure updates mailbox capacity and drop policy.
// cap <= 0 means unlimited; empty policy preserves the current policy.
func (m *SteeringMailbox) Configure(cap int, policy QueueDropPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cap = cap
	if policy != "" {
		m.dropPolicy = policy
	}
}

// Len returns the number of staged steering messages without draining.
// PendingFor projects only gateway inputs submitted by the given owner.
// It never consumes staged input or exposes channel/DM inputs.
func (m *SteeringMailbox) PendingFor(owner string) []PendingSteeringInput {
	out := make([]PendingSteeringInput, 0)
	if m == nil || owner == "" {
		return out
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, item := range m.items {
		if item.Source == "gateway" && item.SenderID == owner && item.EventID != "" {
			out = append(out, PendingSteeringInput{ID: item.EventID, Message: item.Text, CreatedAt: item.CreatedAt})
		}
	}
	return out
}

type PendingSteeringInput struct {
	ID        string `json:"id"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"createdAt"`
}

func (m *SteeringMailbox) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}

// Stats returns a snapshot of local mailbox accounting.
func (m *SteeringMailbox) Stats() SteeringMailboxStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stats
}

// ─── SteeringMailboxRegistry ──────────────────────────────────────────────────

// SteeringMailboxRegistry manages per-session active-run steering mailboxes.
type SteeringMailboxRegistry struct {
	mu         sync.Mutex
	mailboxes  map[string]*SteeringMailbox
	defaultCap int
	dropPolicy QueueDropPolicy
}

// NewSteeringMailboxRegistry creates a registry with given defaults.
func NewSteeringMailboxRegistry(defaultCap int, policy QueueDropPolicy) *SteeringMailboxRegistry {
	return &SteeringMailboxRegistry{
		mailboxes:  make(map[string]*SteeringMailbox),
		defaultCap: defaultCap,
		dropPolicy: policy,
	}
}

// Get returns the mailbox for sessionID, creating it if needed.
func (r *SteeringMailboxRegistry) Get(sessionID string) *SteeringMailbox {
	r.mu.Lock()
	defer r.mu.Unlock()
	mailbox, ok := r.mailboxes[sessionID]
	if !ok {
		mailbox = NewSteeringMailbox(r.defaultCap, r.dropPolicy)
		r.mailboxes[sessionID] = mailbox
	}
	return mailbox
}

// GetIfExists returns the existing mailbox for sessionID without allocating one.
func (r *SteeringMailboxRegistry) GetIfExists(sessionID string) *SteeringMailbox {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mailboxes[sessionID]
}

// Delete removes the mailbox for sessionID.
func (r *SteeringMailboxRegistry) Delete(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.mailboxes, sessionID)
}

// Stats returns aggregate active-run steering pressure without mutating mailboxes.
func (r *SteeringMailboxRegistry) Stats() QueueRegistryStats {
	if r == nil {
		return QueueRegistryStats{}
	}
	r.mu.Lock()
	mailboxes := make([]*SteeringMailbox, 0, len(r.mailboxes))
	for _, mailbox := range r.mailboxes {
		if mailbox != nil {
			mailboxes = append(mailboxes, mailbox)
		}
	}
	r.mu.Unlock()
	stats := QueueRegistryStats{Sessions: len(mailboxes)}
	for _, mailbox := range mailboxes {
		stats.PendingTurns += mailbox.Len()
	}
	return stats
}

// Clear removes staged steering state for sessionID without deleting the
// mailbox object. It is a no-op when no mailbox exists.
func (r *SteeringMailboxRegistry) Clear(sessionID string) {
	r.mu.Lock()
	mailbox := r.mailboxes[sessionID]
	r.mu.Unlock()
	if mailbox != nil {
		mailbox.Clear()
	}
}

// RestoreDrained returns previously drained, already-accepted steering items to
// the session mailbox without applying enqueue dedupe/capacity again.
func (r *SteeringMailboxRegistry) RestoreDrained(sessionID string, items []SteeringMessage) int {
	if len(items) == 0 {
		return 0
	}
	return r.Get(sessionID).RestoreDrained(items)
}

func (m *SteeringMailbox) pruneRecentIDs(now time.Time) {
	if m.seenTTL <= 0 {
		return
	}
	for id, ts := range m.recentIDs {
		if now.Sub(ts) > m.seenTTL {
			delete(m.recentIDs, id)
		}
	}
}

func steeringPriorityRank(priority SteeringPriority) int {
	switch priority {
	case SteeringPriorityUrgent:
		return 0
	default:
		return 1
	}
}
