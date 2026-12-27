// Package relaypool fans out Nostr operations without using the pinned
// nostr.Relay.Publish or Auth code. Each endpoint owns its socket and correlates OKs
// without the upstream disconnect callback race.
package relaypool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	nostr "fiatjaf.com/nostr"
)

type Pool struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	mu                  sync.Mutex
	workers             sync.WaitGroup
	endpoints           map[string]*endpoint
	AuthRequiredHandler func(context.Context, *nostr.Event) error
	requiredSigner      func(context.Context, *nostr.Event) error
}

func NewPool() *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{ctx: ctx, cancel: cancel, endpoints: make(map[string]*endpoint)}
}

// NewAuthenticatedPool creates a dedicated single-identity pool. No socket is
// published to any caller until its NIP-42 challenge receives a positive OK.
func NewAuthenticatedPool(sign func(context.Context, *nostr.Event) error) (*Pool, error) {
	if sign == nil {
		return nil, errors.New("authenticated relay pool requires a signer")
	}
	p := NewPool()
	p.requiredSigner = sign
	p.AuthRequiredHandler = sign
	return p, nil
}

// Close cancels all connection IO, AUTH, backoff and stream workers and
// waits for pool-owned goroutines. It is safe to call more than once.
func (p *Pool) Close(string) {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.workers.Wait()
}

func (p *Pool) start(fn func()) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return false
	}
	p.workers.Go(fn)
	return true
}

func (p *Pool) operationContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

func (p *Pool) CheckRelay(ctx context.Context, url string) error {
	c, err := p.endpoint(nostr.NormalizeURL(url)).acquire(ctx)
	if err == nil {
		c.release()
	}
	return err
}

// WatchRelayConnections reports each established socket generation once.
// The endpoint owns reconnect backoff; a subscriber never polls for readiness.
func (p *Pool) WatchRelayConnections(ctx context.Context, url string, connected func(bool)) {
	ctx, done := p.operationContext(ctx)
	defer done()
	endpoint := p.endpoint(nostr.NormalizeURL(url))
	for ctx.Err() == nil {
		conn, err := endpoint.acquire(ctx)
		if err != nil {
			continue
		}
		connected(true)
		select {
		case <-conn.ctx.Done():
		case <-ctx.Done():
		}
		conn.release()
		connected(false)
	}
}

type PublishResult struct {
	Acknowledged bool
	RelayURL     string
	Relay        *nostr.Relay
	Error        error
	Message      string
}

func prefix(reason string) string {
	p, _, _ := strings.Cut(reason, ":")
	return p
}

func backoff(ctx context.Context, retry int) bool {
	timer := time.NewTimer(time.Second << retry)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

const rateRetries = 3

func (p *Pool) publish(ctx context.Context, url string, evt nostr.Event) PublishResult {
	out := PublishResult{RelayURL: url}
	ctx, done := p.operationContext(ctx)
	defer done()
	r, err := p.endpoint(url).acquire(ctx)
	if err != nil {
		out.Error = err
		return out
	}
	defer r.release()
	authed := false
	for retry := 0; ; {
		out.Acknowledged = false
		ack, err := r.exchange(ctx, evt.ID, nostr.EventEnvelope{Event: evt})
		if err != nil {
			out.Error = err
			return out
		}
		out.Acknowledged = true
		out.Message = ack.Reason
		if ack.OK {
			out.Error = nil
			return out
		}
		out.Error = errors.New(ack.Reason)
		if ack.Reason == "" {
			out.Error = errors.New("relay rejected EVENT without an OK reason")
		}
		switch prefix(ack.Reason) {
		case "auth-required":
			if authed || p.AuthRequiredHandler == nil {
				return out
			}
			authed = true
			log.Printf("relay %s OK=false: %s", url, ack.Reason)
			if err := r.authenticate(ctx, p.AuthRequiredHandler); err != nil {
				out.Error = errors.Join(out.Error, err)
				return out
			}
		case "rate-limited":
			if retry >= rateRetries {
				return out
			}
			log.Printf("relay %s OK=false: %s", url, ack.Reason)
			if !backoff(ctx, retry) {
				out.Error = errors.Join(out.Error, ctx.Err())
				return out
			}
			retry++
		default:
			return out
		}
	}
}

func (p *Pool) PublishMany(ctx context.Context, urls []string, evt nostr.Event) chan PublishResult {
	urls = unique(urls)
	ch := make(chan PublishResult, len(urls))
	if !p.start(func() {
		defer close(ch)
		var wg sync.WaitGroup
		for _, url := range urls {
			wg.Go(func() { ch <- p.PublishRelay(ctx, url, evt) })
		}
		wg.Wait()
	}) {
		for _, url := range urls {
			ch <- PublishResult{RelayURL: url, Error: errPoolClosed}
		}
		close(ch)
	}
	return ch
}

func unique(urls []string) []string {
	seen := make(map[string]bool, len(urls))
	out := make([]string, 0, len(urls))
	for _, url := range urls {
		url = nostr.NormalizeURL(url)
		if !seen[url] {
			seen[url] = true
			out = append(out, url)
		}
	}
	return out
}

// A relay value on an event or CLOSED notification is endpoint metadata only;
// application I/O always goes through the endpoint-owned websocket.
type RelayClosed struct {
	Reason      string
	Relay       *nostr.Relay
	HandledAuth bool
	Detail      *RelayClosedError
	Err         error
}

type SubscriptionHealth string

const (
	SubscriptionConnected    SubscriptionHealth = "connected"
	SubscriptionDisconnected SubscriptionHealth = "disconnected"
	SubscriptionAuthFailed   SubscriptionHealth = "auth_failed"
)

func (p *Pool) runSubscription(ctx context.Context, url string, filter nostr.Filter, live, ephemeral bool, onHealth func(SubscriptionHealth), onRequest func(), receive func(*nostr.Event) bool, closed func(RelayClosed)) {
	meta := &nostr.Relay{URL: url}
	var health SubscriptionHealth
	setHealth := func(next SubscriptionHealth) {
		if onHealth != nil && ctx.Err() == nil && health != next {
			health = next
			onHealth(next)
		}
	}
	report := func(err error, handled bool) {
		var detail *RelayClosedError
		reason := err.Error()
		if errors.As(err, &detail) {
			reason = detail.Reason
			if err != detail {
				log.Printf("relay %s AUTH retry failed: %v", url, err)
			}
		}
		if !handled {
			if detail != nil && (detail.Prefix == "auth-required" || detail.Prefix == "restricted") {
				setHealth(SubscriptionAuthFailed)
			} else {
				setHealth(SubscriptionDisconnected)
			}
		}
		log.Printf("relay %s subscription: %s (handled=%t)", url, reason, handled)
		closed(RelayClosed{Relay: meta, Reason: reason, HandledAuth: handled, Detail: detail, Err: err})
	}
	ctx, done := p.operationContext(ctx)
	defer done()
	endpoint := p.endpoint(url)
	var lease *connection
	defer func() {
		if lease != nil {
			lease.release()
		}
	}()
	originalSince := filter.Since
	latest, pruneAt := nostr.Timestamp(0), nostr.Timestamp(0)
	seen := make(map[nostr.ID]nostr.Timestamp)
	requestEOSE := false
	deliver := func(evt *nostr.Event) bool {
		if evt == nil {
			requestEOSE = true
			setHealth(SubscriptionConnected)
			return receive(nil)
		}
		if onRequest != nil {
			// This path delegates deduplication to the transactional consumer;
			// receipt alone must not suppress redelivery after a failed commit.
			return receive(evt)
		}
		if _, duplicate := seen[evt.ID]; duplicate {
			return true
		}
		seen[evt.ID] = evt.CreatedAt
		if !receive(evt) {
			return false
		}
		// Do not let a future-dated event push the reconnect cursor ahead
		// of wall time and suppress otherwise valid catch-up events.
		latest = max(latest, min(evt.CreatedAt, nostr.Now()))
		if live && requestEOSE && latest >= pruneAt {
			for id, createdAt := range seen {
				if createdAt < latest-60 {
					delete(seen, id)
				}
			}
			pruneAt = latest + 30
		}
		return true
	}
	resume := func() {
		// A partial backfill may be newest-first. Keep its filter until EOSE
		// rather than advancing past older events that haven't been delivered.
		if onRequest == nil && requestEOSE && !ephemeral && latest > 0 {
			filter.Since = max(originalSince, latest-2)
			filter.LimitZero = false
			for id, createdAt := range seen {
				if createdAt < filter.Since {
					delete(seen, id)
				}
			}
		}
	}
	for ctx.Err() == nil {
		r, err := endpoint.acquire(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !live {
				report(err, false)
				return
			}
			setHealth(SubscriptionDisconnected)
			log.Printf("relay %s: %v (reconnecting)", url, err)
			continue
		}
		lease = r
		authed := false
		retry := 0
	generation:
		for {
			requestEOSE = false
			if onRequest != nil {
				onRequest()
			}
			err = r.subscribe(ctx, filter, deliver)
			if err == nil || ctx.Err() != nil {
				return
			}
			var detail *RelayClosedError
			if errors.As(err, &detail) {
				switch detail.Prefix {
				case "auth-required":
					if !authed && p.AuthRequiredHandler != nil {
						authed = true
						if authErr := r.authenticate(ctx, p.AuthRequiredHandler); authErr == nil {
							report(err, true)
							continue
						} else {
							err = errors.Join(err, authErr)
							if live && r.disconnected() {
								break generation
							}
						}
					}
				case "rate-limited":
					if retry < rateRetries {
						log.Printf("relay %s CLOSED: %s", url, detail.Reason)
						if !backoff(ctx, retry) {
							return
						}
						retry++
						continue
					}
				}
			} else if live {
				if r.disconnected() {
					break
				}
				if errors.Is(err, ErrSubscriptionOverflow) {
					resume()
					log.Printf("relay %s subscription: %v (reissuing REQ)", url, err)
					continue
				}
			}
			report(err, false)
			return
		}
		resume()
		setHealth(SubscriptionDisconnected)
		log.Printf("relay %s subscription: %v (reconnecting)", url, err)
		r.release()
		lease = nil
	}
}

// FetchRelay reads a single relay until EOSE or until receive declines another
// event. Unlike an events-only stream, it returns the terminal relay error.
func (p *Pool) FetchRelay(ctx context.Context, url string, f nostr.Filter, receive func(nostr.Event) bool) error {
	var failure error
	p.runSubscription(ctx, nostr.NormalizeURL(url), f, false, false, nil, nil, func(evt *nostr.Event) bool {
		return evt != nil && receive(*evt)
	}, func(rc RelayClosed) {
		if !rc.HandledAuth {
			failure = rc.Err
		}
	})
	if failure != nil {
		return failure
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.ctx.Err()
}

func (p *Pool) subscribeMany(ctx context.Context, urls []string, filter nostr.Filter, opts nostr.SubscriptionOptions, fetch, notify, ephemeral bool, onHealth func(string, SubscriptionHealth)) (chan nostr.RelayEvent, chan RelayClosed, chan struct{}) {
	urls = unique(urls)
	events := make(chan nostr.RelayEvent)
	closed := make(chan RelayClosed)
	eose := make(chan struct{})
	var workers, store sync.WaitGroup
	store.Add(len(urls))
	var seenMu sync.Mutex
	seen := make(map[nostr.ID]time.Time)
	lastPrune := time.Now()
	duplicate := func(id nostr.ID) bool {
		seenMu.Lock()
		defer seenMu.Unlock()
		now := time.Now()
		if !fetch && now.Sub(lastPrune) >= time.Minute {
			for id, when := range seen {
				if now.Sub(when) >= time.Minute {
					delete(seen, id)
				}
			}
			lastPrune = now
		}
		_, ok := seen[id]
		seen[id] = now
		return ok
	}
	if !p.start(func() {
		for _, url := range urls {
			workers.Go(func() {
				var reached bool
				defer func() {
					if !reached {
						store.Done()
					}
				}()
				relay := &nostr.Relay{URL: url}
				var health func(SubscriptionHealth)
				if onHealth != nil {
					health = func(state SubscriptionHealth) { onHealth(url, state) }
				}
				p.runSubscription(ctx, url, filter, !fetch, ephemeral, health, nil, func(evt *nostr.Event) bool {
					if evt == nil {
						if !reached {
							reached = true
							store.Done()
						}
						return !fetch
					}
					if opts.CheckDuplicate != nil {
						if opts.CheckDuplicate(evt.ID, url) {
							return true
						}
					} else if duplicate(evt.ID) {
						return true
					}
					select {
					case events <- nostr.RelayEvent{Event: *evt, Relay: relay}:
						return true
					case <-ctx.Done():
						return false
					case <-p.ctx.Done():
						return false
					}
				}, func(reason RelayClosed) {
					if notify {
						select {
						case closed <- reason:
						case <-ctx.Done():
						case <-p.ctx.Done():
						}
					}
				})
			})
		}
		eoseDone := make(chan struct{})
		go func() { store.Wait(); close(eose); close(eoseDone) }()
		workers.Wait()
		<-eoseDone
		close(closed)
		close(events)
	}) {
		close(eose)
		close(closed)
		close(events)
	}
	return events, closed, eose
}

func (p *Pool) FetchMany(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) chan nostr.RelayEvent {
	e, _, _ := p.subscribeMany(ctx, urls, f, opts, true, false, false, nil)
	return e
}

// FetchManyNotifyClosed reports each relay's CLOSED and transport failures
// as well as the merged backfill events. Both channels close after completion.
func (p *Pool) FetchManyNotifyClosed(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan RelayClosed) {
	e, c, _ := p.subscribeMany(ctx, urls, f, opts, true, true, false, nil)
	return e, c
}

// Backfill consumes both streams through EOSE, without mistaking a rejected
// query for an empty result. Callers decide how to use partial results.
func (p *Pool) Backfill(ctx context.Context, urls []string, f nostr.Filter, receive func(nostr.RelayEvent)) error {
	events, closed := p.FetchManyNotifyClosed(ctx, urls, f, nostr.SubscriptionOptions{})
	var failures []error
	for events != nil || closed != nil {
		select {
		case <-ctx.Done():
			return errors.Join(append(failures, ctx.Err())...)
		case re, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			receive(re)
		case rc, ok := <-closed:
			if !ok {
				closed = nil
				continue
			}
			if !rc.HandledAuth {
				failures = append(failures, fmt.Errorf("relay %s: %w", rc.Relay.URL, rc.Err))
			}
		}
	}
	return errors.Join(failures...)
}

func (p *Pool) SubscribeMany(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) chan nostr.RelayEvent {
	e, _, _ := p.subscribeMany(ctx, urls, f, opts, false, false, false, nil)
	return e
}
func (p *Pool) SubscribeManyNotifyEOSE(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan struct{}) {
	e, _, end := p.subscribeMany(ctx, urls, f, opts, false, false, false, nil)
	return e, end
}
func (p *Pool) SubscribeManyNotifyClosed(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan RelayClosed) {
	return p.SubscribeManyWithHealth(ctx, urls, f, opts, nil)
}

// SubscribeManyWithHealth adds per-relay health without changing CLOSED or
// EVENT delivery for a live subscription.
func (p *Pool) SubscribeManyWithHealth(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions, health func(string, SubscriptionHealth)) (chan nostr.RelayEvent, chan RelayClosed) {
	e, c, _ := p.subscribeMany(ctx, urls, f, opts, false, true, false, health)
	return e, c
}

// SubscribeManyEphemeralWithHealth keeps the caller's filter on reconnect.
// Non-retained replies cannot be recovered by advancing a since cursor.
func (p *Pool) SubscribeManyEphemeralWithHealth(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions, health func(string, SubscriptionHealth)) (chan nostr.RelayEvent, chan RelayClosed) {
	e, c, _ := p.subscribeMany(ctx, urls, f, opts, false, true, true, health)
	return e, c
}

type Subscription struct {
	Events            <-chan nostr.Event
	EndOfStoredEvents <-chan struct{}
	ClosedReason      <-chan string
	cancel            context.CancelFunc
}

func (s *Subscription) Unsub() { s.cancel() }

func (p *Pool) SubscribeRelay(ctx context.Context, url string, f nostr.Filter) *Subscription {
	return p.SubscribeRelayWithHealth(ctx, url, f, nil)
}

// SubscribeRelayWithHealth observes actual stream health across the pool's
// internal reconnects, including EOSE on subsequent connections. The standard
// Events, EOSE and terminal CLOSED streams retain their existing semantics.
func (p *Pool) SubscribeRelayWithHealth(ctx context.Context, url string, f nostr.Filter, onHealth func(SubscriptionHealth)) *Subscription {
	ctx, cancel := context.WithCancel(ctx)
	events := make(chan nostr.Event)
	eose := make(chan struct{})
	closed := make(chan string)
	if !p.start(func() {
		defer close(events)
		defer cancel()
		reached := false
		p.runSubscription(ctx, nostr.NormalizeURL(url), f, true, false, onHealth, nil, func(evt *nostr.Event) bool {
			if evt == nil {
				if !reached {
					reached = true
					close(eose)
				}
				return true
			}
			select {
			case events <- *evt:
				return true
			case <-ctx.Done():
				return false
			case <-p.ctx.Done():
				return false
			}
		}, func(rc RelayClosed) {
			if rc.HandledAuth {
				return
			}
			select {
			case closed <- rc.Reason:
			case <-ctx.Done():
			case <-p.ctx.Done():
			}
		})
	}) {
		cancel()
		close(events)
	}
	return &Subscription{events, eose, closed, cancel}
}

// PublishRelay publishes to a single endpoint, with the same response handling as PublishMany.
func (p *Pool) PublishRelay(ctx context.Context, url string, evt nostr.Event) PublishResult {
	result := p.publish(ctx, nostr.NormalizeURL(url), evt)
	if result.Error != nil {
		log.Printf("relay %s publish: %v", result.RelayURL, result.Error)
	}
	return result
}

// RelayUpdateKind identifies an item on the ordered authenticated stream.
type RelayUpdateKind uint8

const (
	RelayRequested RelayUpdateKind = iota + 1
	RelayEvent
	RelayEOSE
	RelayTerminal
	RelayDisconnected
	RelayReauthenticating
)

// RelayUpdate identifies the REQ and socket generation that produced an item.
// Closed is present for a terminal relay CLOSED; Err also covers transport
// failures and failed AUTH. The next RelayRequested starts a new backfill.
type RelayUpdate struct {
	Kind      RelayUpdateKind
	RequestID string
	Relay     *AuthenticatedRelay
	Event     *nostr.Event
	Closed    *RelayClosedError
	Err       error
}

// SubscribeAuthenticatedRelay runs one multi-filter REQ at a time. It reports
// each REQ's EOSE in order, without advancing any filter or rewriting limit:0.
// The caller must cancel ctx to unsubscribe if it stops draining updates.
// Durable consumers still own deduplication across REQs (including retries).
func (p *Pool) SubscribeAuthenticatedRelay(ctx context.Context, url string, filters ...nostr.Filter) (<-chan RelayUpdate, error) {
	url = nostr.NormalizeURL(url)
	if p.requiredSigner == nil || url == "" || len(filters) == 0 {
		return nil, errors.New("authenticated subscription requires an authenticated pool, URL and filters")
	}
	filters = append([]nostr.Filter(nil), filters...)
	updates := make(chan RelayUpdate)
	if !p.start(func() {
		defer close(updates)
		ctx, done := p.operationContext(ctx)
		defer done()
		send := func(update RelayUpdate) bool {
			select {
			case updates <- update:
				return true
			case <-ctx.Done():
				return false
			}
		}
		e := p.endpoint(url)
		for ctx.Err() == nil {
			c, err := e.acquire(ctx)
			if err != nil {
				if ctx.Err() != nil || !send(RelayUpdate{Kind: RelayDisconnected, Err: err}) {
					return
				}
				continue
			}
			update := p.runAuthenticatedRequest(ctx, c, filters, send)
			c.release()
			if ctx.Err() != nil || update.Kind == 0 || !send(update) || update.Kind == RelayTerminal {
				return
			}
		}
	}) {
		return nil, errPoolClosed
	}
	return updates, nil
}

func (p *Pool) runAuthenticatedRequest(ctx context.Context, c *connection, filters []nostr.Filter, send func(RelayUpdate) bool) RelayUpdate {
	update := RelayUpdate{Relay: &AuthenticatedRelay{c: c}}
	for retried := false; ; {
		var seen relayEventWindow
		var admitted <-chan struct{}
		err := c.subscribeFilters(ctx, filters, func(id string, generation <-chan struct{}) bool {
			admitted = generation
			update.RequestID = id
			update.Kind = RelayRequested
			return send(update)
		}, func(evt *nostr.Event) bool {
			item := update
			item.Kind = RelayEOSE
			if evt != nil {
				if !seen.accept(*evt) {
					return true
				}
				item.Kind, item.Event = RelayEvent, evt
			}
			return send(item)
		})
		if err == nil || ctx.Err() != nil {
			return RelayUpdate{}
		}
		update.Err, update.Closed = err, nil
		closed := errors.As(err, &update.Closed)
		changed := errors.Is(err, ErrAuthGenerationChanged)
		if changed || (closed && update.Closed.Prefix == "auth-required" && !retried) {
			update.Kind = RelayReauthenticating
			if !send(update) {
				return RelayUpdate{}
			}
			var authErr error
			if changed {
				authErr = c.authenticate(ctx, p.requiredSigner)
			} else {
				retried = true
				authErr = c.retryAuth(ctx, admitted)
			}
			if authErr == nil {
				update.Err, update.Closed = nil, nil
				continue
			}
			update.Err = errors.Join(err, authErr)
			if c.disconnected() {
				update.Kind = RelayDisconnected
				return update
			}
		}
		if closed || changed {
			update.Kind = RelayTerminal
			return update
		}
		// Overflow is a gap, not a successful backfill. Retire this generation
		// so the next REQ follows the normal backoff and reconciliation path.
		if c.disconnected() || errors.Is(err, ErrSubscriptionOverflow) {
			c.cancel()
			update.Kind = RelayDisconnected
		} else {
			update.Kind = RelayTerminal
		}
		return update
	}
}

// WithAuthenticatedRelay holds one authenticated socket for an operation. The
// handle never reconnects; do not retain it past the callback.
func (p *Pool) WithAuthenticatedRelay(ctx context.Context, url string, run func(*AuthenticatedRelay) error) error {
	url = nostr.NormalizeURL(url)
	if p.requiredSigner == nil || url == "" {
		return errors.New("authenticated relay operation requires an authenticated pool and URL")
	}
	c, err := p.endpoint(url).acquire(ctx)
	if err != nil {
		return err
	}
	defer c.release()
	return run(&AuthenticatedRelay{c: c})
}

// WatchRelaySnapshot uses the supplied filter unchanged on every REQ, including
// after reconnect or AUTH. It delivers onRequest, EVENT and EOSE in wire order
// so the consumer can discard an incomplete snapshot and commit at EOSE.
// The consumer owns event deduplication across requests.
func (p *Pool) WatchRelaySnapshot(ctx context.Context, url string, f nostr.Filter, onRequest func(), receive func(nostr.Event), onEOSE func(), report func(RelayClosed)) {
	p.runSubscription(ctx, nostr.NormalizeURL(url), f, true, false, nil, func() { onRequest() }, func(evt *nostr.Event) bool {
		if evt == nil {
			onEOSE()
		} else {
			receive(*evt)
		}
		return ctx.Err() == nil
	}, func(rc RelayClosed) {
		if !rc.HandledAuth {
			report(rc)
		}
	})
}
