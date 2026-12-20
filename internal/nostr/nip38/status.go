// Package nip38 implements NIP-38 User Statuses (kind 30315).
//
// NIP-38 defines replaceable status events that let agents broadcast their
// current activity as a structured status + optional free-form note.
//
// Supported status values:
//   - "idle"       – agent is available and not processing anything
//   - "typing"     – agent is composing a response to a DM
//   - "updating"   – agent is executing a tool or background task
//   - "dnd"        – agent is busy and will not respond
//   - "offline"    – agent is shutting down or pausing
//
// Cascadia Status Categories (d-tag):
//   - "cascadia:agent"   – Agent status (online, busy, paused, draining, offline, error)
//   - "cascadia:worker"  – Worker status (available, busy, cordoned, draining, maintenance, offline)
//   - "cascadia:service" – Service status (healthy, degraded, unhealthy, deploying, rollback, offline)
//
// Usage:
//
//	ctrl := nip38.NewHeartbeat(nip38.HeartbeatOptions{Keyer: kr, Relays: relays})
//	defer ctrl.Stop()
//	ctrl.SetStatus(ctx, nip38.StatusTyping, "working on your request…")
package nip38

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	nostr "fiatjaf.com/nostr"

	"metiq/internal/nostr/events"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

// ─────────────────────────────────────────────────────────────────────────────
// Cascadia Status Categories (d-tag values)
// ─────────────────────────────────────────────────────────────────────────────

const (
	// CategoryAgent is the d-tag for agent status events.
	CategoryAgent = "cascadia:agent"

	// CategoryWorker is the d-tag for worker status events.
	CategoryWorker = "cascadia:worker"

	// CategoryService is the d-tag for service status events.
	CategoryService = "cascadia:service"

	// CategoryGeneral is the default d-tag for backward compatibility.
	CategoryGeneral = "general"
)

// ─────────────────────────────────────────────────────────────────────────────
// Agent Status Values
// ─────────────────────────────────────────────────────────────────────────────

const (
	// StatusIdle indicates the agent is available and not processing anything.
	StatusIdle = "idle"

	// StatusTyping indicates the agent is composing a response to a DM.
	StatusTyping = "typing"

	// StatusUpdating indicates the agent is executing a tool or background task.
	StatusUpdating = "updating"

	// StatusDND indicates the agent is busy and will not respond.
	StatusDND = "dnd"

	// StatusOffline indicates the agent is shutting down or pausing.
	StatusOffline = "offline"

	// StatusOnline indicates the agent is online and ready.
	StatusOnline = "online"

	// StatusBusy indicates the agent is processing a request.
	StatusBusy = "busy"

	// StatusPaused indicates the agent is temporarily paused.
	StatusPaused = "paused"

	// StatusDraining indicates the agent is draining (finishing current work before shutdown).
	StatusDraining = "draining"

	// StatusError indicates the agent encountered an error.
	StatusError = "error"
)

// ─────────────────────────────────────────────────────────────────────────────
// Worker Status Values
// ─────────────────────────────────────────────────────────────────────────────

const (
	// WorkerAvailable indicates the worker is available for new tasks.
	WorkerAvailable = "available"

	// WorkerBusy indicates the worker is processing a task.
	WorkerBusy = "busy"

	// WorkerCordoned indicates the worker is cordoned off (no new work).
	WorkerCordoned = "cordoned"

	// WorkerDraining indicates the worker is draining (finishing current work).
	WorkerDraining = "draining"

	// WorkerMaintenance indicates the worker is under maintenance.
	WorkerMaintenance = "maintenance"

	// WorkerOffline indicates the worker is offline.
	WorkerOffline = "offline"
)

// ─────────────────────────────────────────────────────────────────────────────
// Service Status Values
// ─────────────────────────────────────────────────────────────────────────────

const (
	// ServiceHealthy indicates the service is healthy.
	ServiceHealthy = "healthy"

	// ServiceDegraded indicates the service is degraded (partial functionality).
	ServiceDegraded = "degraded"

	// ServiceUnhealthy indicates the service is unhealthy.
	ServiceUnhealthy = "unhealthy"

	// ServiceDeploying indicates the service is deploying.
	ServiceDeploying = "deploying"

	// ServiceRollback indicates the service is rolling back.
	ServiceRollback = "rollback"

	// ServiceOffline indicates the service is offline.
	ServiceOffline = "offline"
)

// ─────────────────────────────────────────────────────────────────────────────
// Heartbeat Controller
// ─────────────────────────────────────────────────────────────────────────────

// HeartbeatOptions configures the NIP-38 heartbeat controller.
type HeartbeatOptions struct {
	// Keyer is used to sign status events. Required.
	Keyer nostr.Keyer
	// Relays is the list of relay URLs to publish status events to.
	Relays []string
	// IdleInterval is how often to re-publish the idle status (default: 5min).
	IdleInterval time.Duration
	// DefaultContent is optional free-form text published with the idle status.
	DefaultContent string
	// Category is deprecated. NIP-38 requires d to contain the status type;
	// it is retained only so older configuration still decodes.
	Category string
	// Enabled can be set to false to skip all publishing (no-op mode).
	Enabled bool
}

// Heartbeat manages a continuous NIP-38 status feed.
type Heartbeat struct {
	opts       HeartbeatOptions
	pool       *relaypool.Pool
	pubkey     nostr.PubKey
	mu         sync.Mutex
	current    string
	currentMsg string
	ticker     *time.Ticker
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// NewHeartbeat creates and starts a NIP-38 heartbeat controller.
// It immediately publishes an idle status and starts the refresh ticker.
func NewHeartbeat(parent context.Context, opts HeartbeatOptions) (*Heartbeat, error) {
	if !opts.Enabled {
		// Return a no-op heartbeat.
		ctx, cancel := context.WithCancel(parent)
		return &Heartbeat{opts: opts, ctx: ctx, cancel: cancel}, nil
	}
	if opts.Keyer == nil {
		return nil, fmt.Errorf("nip38: Keyer is required")
	}
	if len(opts.Relays) == 0 {
		return nil, fmt.Errorf("nip38: at least one relay is required")
	}
	if opts.IdleInterval <= 0 {
		opts.IdleInterval = 5 * time.Minute
	}
	pk, err := opts.Keyer.GetPublicKey(parent)
	if err != nil {
		return nil, fmt.Errorf("nip38: get public key: %w", err)
	}

	ctx, cancel := context.WithCancel(parent)
	h := &Heartbeat{
		opts:    opts,
		pool:    nostruntime.NewPoolNIP42(opts.Keyer),
		pubkey:  pk,
		current: StatusIdle,
		ticker:  time.NewTicker(opts.IdleInterval),
		ctx:     ctx,
		cancel:  cancel,
	}

	// Publish initial idle status.
	h.publish(ctx, StatusIdle, opts.DefaultContent, 0)

	// Start background refresh goroutine.
	h.wg.Add(1)
	go h.loop()

	return h, nil
}

// SetStatus publishes a new status event immediately.
// expiry is an optional Unix timestamp after which the status expires (0 = no expiry).
// The publish is dispatched asynchronously so callers are never blocked by relay
// latency or failures (status events are best-effort indicators).
func (h *Heartbeat) SetStatus(ctx context.Context, status, content string, expiry int64) {
	if !h.opts.Enabled {
		return
	}
	h.mu.Lock()
	h.current = status
	h.currentMsg = content
	h.mu.Unlock()
	go h.publish(ctx, status, content, expiry)
}

// SetIdle transitions to idle status (useful when an agent turn completes).
func (h *Heartbeat) SetIdle(ctx context.Context) {
	h.SetStatus(ctx, StatusIdle, h.opts.DefaultContent, 0)
}

// SetTyping transitions to typing status (call when composing a DM reply).
func (h *Heartbeat) SetTyping(ctx context.Context, note string) {
	h.SetStatus(ctx, StatusTyping, note, 0)
}

// SetUpdating transitions to updating status (call when running tools).
func (h *Heartbeat) SetUpdating(ctx context.Context, note string) {
	h.SetStatus(ctx, StatusUpdating, note, 0)
}

// SetOnline transitions to online status (agent is ready).
func (h *Heartbeat) SetOnline(ctx context.Context, note string) {
	h.SetStatus(ctx, StatusOnline, note, 0)
}

// SetBusy transitions to busy status (agent is processing).
func (h *Heartbeat) SetBusy(ctx context.Context, note string) {
	h.SetStatus(ctx, StatusBusy, note, 0)
}

// SetDraining transitions to draining status (finishing current work before shutdown).
func (h *Heartbeat) SetDraining(ctx context.Context, note string) {
	h.SetStatus(ctx, StatusDraining, note, 0)
}

// Stop publishes an offline status and shuts down the heartbeat.
// Safe to call on a nil receiver (no-op).
func (h *Heartbeat) Stop() {
	if h == nil {
		return
	}
	if h.opts.Enabled {
		h.publish(h.ctx, StatusOffline, "", 0)
	}
	h.cancel()
	if h.ticker != nil {
		h.ticker.Stop()
	}
	if h.pool != nil {
		h.pool.Close("nip38 heartbeat stopped")
	}
	h.wg.Wait()
}

func (h *Heartbeat) loop() {
	defer h.wg.Done()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-h.ticker.C:
			h.mu.Lock()
			cur := h.current
			msg := h.currentMsg
			h.mu.Unlock()
			// On tick, re-publish current status (keeps it fresh and
			// updates the timestamp so subscribers know the agent is alive).
			h.publish(h.ctx, cur, msg, 0)
		}
	}
}

// UserStatus is the interoperable NIP-38 representation. LegacyCategory is
// populated only when parsing swarmstr's former d=<category>, status=<type>
// encoding.
type UserStatus struct {
	Type           string
	Content        string
	Expiration     int64
	LegacyCategory string
}

// BuildStatusEvent constructs an unsigned current-spec kind-30315 event.
func BuildStatusEvent(statusType, content string, expiry int64) (nostr.Event, error) {
	statusType = strings.TrimSpace(statusType)
	if statusType == "" {
		return nostr.Event{}, fmt.Errorf("status type is required")
	}
	tags := nostr.Tags{{"d", statusType}}
	if expiry > 0 {
		tags = append(tags, nostr.Tag{"expiration", strconv.FormatInt(expiry, 10)})
	}
	return nostr.Event{
		Kind:      nostr.Kind(events.KindNIP38Status),
		Content:   content,
		CreatedAt: nostr.Now(),
		Tags:      tags,
	}, nil
}

// ParseStatusEvent reads current NIP-38 events and the pre-parity swarmstr
// encoding where the actual type was stored in a custom status tag.
func ParseStatusEvent(evt nostr.Event) (UserStatus, error) {
	if evt.Kind != nostr.Kind(events.KindNIP38Status) {
		return UserStatus{}, fmt.Errorf("unexpected status kind %d", evt.Kind)
	}
	var parsed UserStatus
	parsed.Content = evt.Content
	var legacyType string
	for _, tag := range evt.Tags {
		if len(tag) < 2 {
			continue
		}
		switch tag[0] {
		case "d":
			parsed.Type = strings.TrimSpace(tag[1])
		case "status":
			legacyType = strings.TrimSpace(tag[1])
		case "expiration":
			if tag[1] == "" {
				continue
			}
			expiry, err := strconv.ParseInt(tag[1], 10, 64)
			if err != nil || expiry <= 0 {
				return UserStatus{}, fmt.Errorf("invalid expiration tag %q", tag[1])
			}
			parsed.Expiration = expiry
		}
	}
	if legacyType != "" {
		parsed.LegacyCategory = parsed.Type
		parsed.Type = legacyType
	}
	if parsed.Type == "" {
		return UserStatus{}, fmt.Errorf("status event missing d tag")
	}
	return parsed, nil
}

func (h *Heartbeat) publish(ctx context.Context, status, content string, expiry int64) {
	evt, err := BuildStatusEvent(status, content, expiry)
	if err != nil {
		log.Printf("nip38: build status event: %v", err)
		return
	}

	if err := h.opts.Keyer.SignEvent(ctx, &evt); err != nil {
		log.Printf("nip38: sign status event: %v", err)
		return
	}

	// Use a dedicated publish context with a longer deadline to properly wait for OK
	// responses from slow relays. The nostr library defaults to 7s if no deadline is
	// set, which causes "given up waiting for OK" errors on slow relays like nos.lol.
	// Status events are best-effort but we should still wait reasonably for the OK.
	pubCtx, pubCancel := context.WithTimeout(ctx, 30*time.Second)
	defer pubCancel()

	published := false
	for result := range h.pool.PublishMany(pubCtx, h.opts.Relays, evt) {
		if result.Error == nil {
			published = true
		} else {
			log.Printf("nip38: publish to %s: %v", result.RelayURL, result.Error)
		}
	}
	if !published && len(h.opts.Relays) > 0 {
		log.Printf("nip38: status event not accepted by any relay (status=%s)", status)
	}
}
