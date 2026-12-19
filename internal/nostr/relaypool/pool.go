// Package relaypool fans out Nostr operations without using the pinned
// nostr.Relay.Publish or Auth code. Its disconnect branch resets okCallbacks
// outside the mutex; operation-owned sockets need no callback registry.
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
	AuthRequiredHandler func(context.Context, *nostr.Event) error
}

func NewPool() *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{ctx: ctx, cancel: cancel}
}

func (p *Pool) Close(string) { p.cancel() }

func (p *Pool) operation(ctx context.Context, url string) (context.Context, *ProtectedRelay, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	done := func() { stop(); cancel() }
	if p.ctx.Err() != nil {
		done()
		return ctx, nil, done, p.ctx.Err()
	}
	dialCtx, endDial := context.WithTimeout(ctx, 10*time.Second)
	defer endDial()
	r, err := dial(dialCtx, url)
	if err != nil {
		done()
		return ctx, nil, done, err
	}
	return ctx, r, func() { done(); r.Close() }, nil
}

func (p *Pool) CheckRelay(ctx context.Context, url string) error {
	_, _, done, err := p.operation(ctx, nostr.NormalizeURL(url))
	defer done()
	return err
}

type PublishResult struct {
	RelayURL string
	Relay    *nostr.Relay
	Error    error
	Message  string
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

// An AUTH deadline is a failure watchdog, never a successful completion signal.
func (p *Pool) authenticate(ctx context.Context, r *ProtectedRelay, url string) error {
	authCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.authenticate(authCtx, url, p.AuthRequiredHandler)
}

const rateRetries = 3

func (p *Pool) publish(ctx context.Context, url string, evt nostr.Event) PublishResult {
	out := PublishResult{RelayURL: url}
	ctx, r, done, err := p.operation(ctx, url)
	defer done()
	if err != nil {
		out.Error = err
		return out
	}
	authed := false
	for retry := 0; ; {
		ack, err := r.Publish(ctx, evt)
		if err != nil {
			out.Error = err
			return out
		}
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
			if err := p.authenticate(ctx, r, url); err != nil {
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
	var wg sync.WaitGroup
	for _, url := range urls {
		wg.Go(func() {
			ch <- p.PublishRelay(ctx, url, evt)
		})
	}
	go func() { wg.Wait(); close(ch) }()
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
// application I/O always goes through the operation-owned websocket.
type RelayClosed struct {
	Reason      string
	Relay       *nostr.Relay
	HandledAuth bool
	Detail      *RelayClosedError
	Err         error
}

func (p *Pool) runSubscription(ctx context.Context, url string, filter nostr.Filter, receive func(*nostr.Event) bool, closed func(RelayClosed)) {
	meta := &nostr.Relay{URL: url}
	report := func(err error, handled bool) {
		var detail *RelayClosedError
		reason := err.Error()
		if errors.As(err, &detail) {
			reason = detail.Reason
			if err != detail {
				log.Printf("relay %s AUTH retry failed: %v", url, err)
			}
		}
		log.Printf("relay %s subscription: %s (handled=%t)", url, reason, handled)
		closed(RelayClosed{Relay: meta, Reason: reason, HandledAuth: handled, Detail: detail, Err: err})
	}
	ctx, r, done, err := p.operation(ctx, url)
	defer done()
	if err != nil {
		if ctx.Err() == nil || !errors.Is(err, context.Canceled) {
			report(err, false)
		}
		return
	}
	authed := false
	for attempt, retry := 0, 0; ; attempt++ {
		err := r.subscribe(ctx, fmt.Sprintf("sub:%d", attempt), filter, receive)
		if err == nil || ctx.Err() != nil {
			return
		}
		var detail *RelayClosedError
		if errors.As(err, &detail) {
			switch detail.Prefix {
			case "auth-required":
				if !authed && p.AuthRequiredHandler != nil {
					authed = true
					if authErr := p.authenticate(ctx, r, url); authErr == nil {
						report(err, true)
						continue
					} else {
						err = errors.Join(err, authErr)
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
		}
		report(err, false)
		return
	}
}

// FetchRelay reads a single relay until EOSE or until receive declines another
// event. Unlike an events-only stream, it returns the terminal relay error.
func (p *Pool) FetchRelay(ctx context.Context, url string, f nostr.Filter, receive func(nostr.Event) bool) error {
	var failure error
	p.runSubscription(ctx, nostr.NormalizeURL(url), f, func(evt *nostr.Event) bool {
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

func (p *Pool) subscribeMany(ctx context.Context, urls []string, filter nostr.Filter, opts nostr.SubscriptionOptions, fetch, notify bool) (chan nostr.RelayEvent, chan RelayClosed, chan struct{}) {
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
	for _, url := range urls {
		workers.Go(func() {
			var reached bool
			defer func() {
				if !reached {
					store.Done()
				}
			}()
			relay := &nostr.Relay{URL: url}
			for reconnect := 0; ; {
				reconnectNeeded := false
				p.runSubscription(ctx, url, filter, func(evt *nostr.Event) bool {
					if evt == nil {
						if !reached {
							reached = true
							store.Done()
						}
						reconnect = 0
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
					if !fetch && reason.Detail == nil {
						reconnectNeeded = true
						return
					}
					if notify {
						select {
						case closed <- reason:
						case <-ctx.Done():
						case <-p.ctx.Done():
						}
					}
				})
				if !reconnectNeeded {
					return
				}
				timer := time.NewTimer(time.Second << min(reconnect, 8))
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				case <-p.ctx.Done():
					timer.Stop()
					return
				}
				reconnect++
			}

		})
	}
	go func() { store.Wait(); close(eose) }()
	go func() { workers.Wait(); close(closed); close(events) }()
	return events, closed, eose
}

func (p *Pool) FetchMany(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) chan nostr.RelayEvent {
	e, _, _ := p.subscribeMany(ctx, urls, f, opts, true, false)
	return e
}

// FetchManyNotifyClosed reports each relay's CLOSED and transport failures
// as well as the merged backfill events. Both channels close after completion.
func (p *Pool) FetchManyNotifyClosed(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan RelayClosed) {
	e, c, _ := p.subscribeMany(ctx, urls, f, opts, true, true)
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
	e, _, _ := p.subscribeMany(ctx, urls, f, opts, false, false)
	return e
}
func (p *Pool) SubscribeManyNotifyEOSE(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan struct{}) {
	e, _, end := p.subscribeMany(ctx, urls, f, opts, false, false)
	return e, end
}
func (p *Pool) SubscribeManyNotifyClosed(ctx context.Context, urls []string, f nostr.Filter, opts nostr.SubscriptionOptions) (chan nostr.RelayEvent, chan RelayClosed) {
	e, c, _ := p.subscribeMany(ctx, urls, f, opts, false, true)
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
	ctx, cancel := context.WithCancel(ctx)
	events := make(chan nostr.Event)
	eose := make(chan struct{})
	closed := make(chan string)
	go func() {
		defer close(events)
		defer cancel()
		reached := false
		p.runSubscription(ctx, nostr.NormalizeURL(url), f, func(evt *nostr.Event) bool {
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
	}()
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
