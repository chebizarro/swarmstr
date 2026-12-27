package relaypool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	nostr "fiatjaf.com/nostr"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const (
	idleLifetime        = time.Minute
	ioWatchdog          = 10 * time.Second
	reconnectMin        = 250 * time.Millisecond
	reconnectMax        = 30 * time.Second
	subscriptionBuffer  = 2048
	maxQueuedFrameBytes = 4 << 20
)

type endpoint struct {
	pool     *Pool
	url      string
	mu       sync.Mutex
	conn     *connection
	dialing  *dialAttempt
	failures int
	retryAt  time.Time
}

type dialAttempt struct {
	done chan struct{}
	conn *connection
	err  error
}

func (p *Pool) endpoint(url string) *endpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.endpoints[url]; e != nil {
		return e
	}
	e := &endpoint{pool: p, url: url}
	p.endpoints[url] = e
	return e
}

func (e *endpoint) acquire(ctx context.Context) (*connection, error) {
	for {
		e.mu.Lock()
		if err := e.pool.ctx.Err(); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		c := e.conn
		if c == nil {
			a := e.dialing
			if a == nil {
				a = &dialAttempt{done: make(chan struct{})}
				e.dialing = a
				delay := time.Until(e.retryAt)
				if !e.pool.start(func() { e.connect(a, delay) }) {
					e.dialing = nil
					e.mu.Unlock()
					return nil, e.pool.ctx.Err()
				}
			}
			e.mu.Unlock()
			select {
			case <-a.done:
				if a.err != nil {
					return nil, a.err
				}
				c = a.conn
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-e.pool.ctx.Done():
				return nil, e.pool.ctx.Err()
			}
		} else {
			e.mu.Unlock()
		}
		if c.retain() {
			return c, nil
		}
		select {
		case <-c.done: // The slot is retired before attempting another dial.
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.pool.ctx.Done():
			return nil, e.pool.ctx.Err()
		}
	}
}

// The slot has exactly one dialing attempt or one active socket. A replacement
// is not published until the old reader has closed its socket and retired it.
func (e *endpoint) connect(a *dialAttempt, delay time.Duration) {
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-e.pool.ctx.Done():
		}
	}
	ctx, cancel := context.WithTimeout(e.pool.ctx, ioWatchdog)
	wire, err := dial(ctx, e.url)
	if err == nil && e.pool.requiredSigner != nil {
		err = wire.authenticate(ctx, e.url, e.pool.requiredSigner)
		if err != nil {
			wire.Close()
			err = fmt.Errorf("authenticate: %w", err)
		}
	}
	cancel()
	e.mu.Lock()
	e.dialing = nil
	if err != nil {
		a.err = fmt.Errorf("connect relay %s: %w", e.url, err)
		e.scheduleRetry(time.Now())
		close(a.done)
		e.mu.Unlock()
		return
	}
	ctx, cancel = context.WithCancel(e.pool.ctx)
	c := &connection{endpoint: e, socket: wire.conn, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		writeSlot: make(chan struct{}, 1), pending: make(map[nostr.ID]*pendingOK),
		subs: make(map[string]*subMailbox), neg: make(map[string]*subMailbox),
		challenge: wire.challenge, challengeChanged: make(chan struct{}),
		auth: make(map[string]*authAttempt)}
	if e.pool.requiredSigner != nil {
		ready := make(chan struct{})
		close(ready)
		c.auth[c.challenge] = &authAttempt{done: ready, cancel: func() {}}
	}
	c.armIdle()
	e.conn = c
	a.conn = c
	close(a.done)
	e.mu.Unlock()

	connectedAt := time.Now()
	err = c.readLoop()
	c.cancel()
	_ = c.socket.CloseNow()
	c.mu.Lock()
	if c.idle != nil {
		c.idle.Stop()
	}
	idleClose := c.idleClose
	c.err = fmt.Errorf("relay %s disconnected: %w", e.url, err)
	for _, pending := range c.pending {
		pending.err = c.err
		close(pending.done)
	}
	clear(c.pending)
	clear(c.subs)
	clear(c.neg)
	c.mu.Unlock()

	e.mu.Lock()
	e.conn = nil
	// A healthy generation resets the connection's failure streak. Short
	// connect/drop cycles keep backing off even if a relay sent EOSE first.
	if idleClose {
		e.failures = 0
		e.retryAt = time.Time{}
	} else {
		if time.Since(connectedAt) >= reconnectMax {
			e.failures = 0
		}
		e.scheduleRetry(time.Now())
	}
	close(c.done)
	e.mu.Unlock()
}

// Called with endpoint.mu held. Full jitter within the upper half of each
// exponential interval avoids synchronized reconnects and zero-delay loops.
func (e *endpoint) scheduleRetry(now time.Time) {
	ceiling := min(reconnectMax, reconnectMin<<min(e.failures, 8))
	e.failures = min(e.failures+1, 8)
	e.retryAt = now.Add(ceiling/2 + rand.N(ceiling/2))
}

type connection struct {
	endpoint  *endpoint
	socket    *websocket.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	err       error // set before done closes
	nextID    atomic.Uint64
	writeSlot chan struct{}

	mu               sync.Mutex
	pending          map[nostr.ID]*pendingOK
	subs             map[string]*subMailbox
	neg              map[string]*subMailbox
	challenge        string
	challengeChanged chan struct{}
	auth             map[string]*authAttempt
	users            int
	idle             *time.Timer
	idleGeneration   uint64
	idleClose        bool
}

func (c *connection) retain() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return false
	}
	c.users++
	if c.idle != nil {
		c.idleGeneration++
		c.idle.Stop()
		c.idle = nil
	}
	return true
}

func (c *connection) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users--
	if c.users == 0 && c.ctx.Err() == nil {
		c.armIdle()
	}
}

// Called before publication or under mu. The generation fences a timer whose
// callback was already scheduled when a new operation stopped the timer.
func (c *connection) armIdle() {
	c.idleGeneration++
	generation := c.idleGeneration
	c.idle = time.AfterFunc(idleLifetime, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.idleGeneration == generation && c.users == 0 && c.ctx.Err() == nil {
			c.idleClose = true
			c.cancel()
		}
	})
}

type pendingOK struct {
	admission authAdmission // AUTH generation in which the shared EVENT was sent
	done      chan struct{}
	ack       nostr.OKEnvelope
	err       error
	waiters   int // guarded by connection.mu
}

type authAttempt struct {
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

type subFrame struct {
	label  string
	fields []json.RawMessage
	size   int
}

// Mailbox accounting and overflow retirement are protected by connection.mu.
// Closing frames is the overflow signal: the consumer sees it only after
// receiving every frame that fit in the mailbox.
type authAdmission struct {
	authGeneration <-chan struct{} // dedicated pools only; set when the request is written
}

type subMailbox struct {
	authAdmission
	frames      chan subFrame
	queuedBytes int
	closeSent   chan struct{} // non-nil once the overflow CLOSE has been queued
}

// ErrSubscriptionOverflow means the relay sent more frames than a subscription
// could buffer before it completed its backfill.
var ErrSubscriptionOverflow = errors.New("subscription receive buffer full")

var ErrAuthGenerationChanged = errors.New("subscription AUTH generation changed")

func (c *connection) overflow(cleanupFrame any, target *subMailbox) {
	target.closeSent = make(chan struct{})
	close(target.frames)
	// The reader never waits for socket writes. Use the same serialized writer
	// as REQ/EVENT; this worker owns the one CLOSE for this mailbox.
	if !c.endpoint.pool.start(func() {
		defer close(target.closeSent)
		cleanup, cancel := context.WithTimeout(c.ctx, ioWatchdog)
		defer cancel()
		_ = c.write(cleanup, cleanupFrame)
	}) {
		close(target.closeSent)
	}
}

func (c *connection) readLoop() error {
	for {
		label, fields, err := readFrame(c.ctx, c.socket)
		if err != nil {
			return err
		}
		switch label {
		case "OK":
			ack, err := readProtectedOK(fields)
			if err != nil {
				return err
			}
			c.mu.Lock()
			if p := c.pending[ack.EventID]; p != nil {
				delete(c.pending, ack.EventID)
				p.ack = ack
				close(p.done)
			}
			c.mu.Unlock()
		case "AUTH":
			challenge, err := readChallenge(fields)
			if err != nil {
				return err
			}
			c.mu.Lock()
			if c.challenge != challenge {
				if attempt := c.auth[c.challenge]; attempt != nil {
					attempt.cancel()
				}
				clear(c.auth)
				c.challenge = challenge
				c.advanceAuthGeneration()
			}
			c.mu.Unlock()
		case "EVENT", "EOSE", "CLOSED", "NEG-OPEN", "NEG-MSG", "NEG-CLOSE", "NEG-ERR":
			var id string
			if len(fields) < 2 || json.Unmarshal(fields[1], &id) != nil {
				continue
			}
			size := len(fields) * 24
			for _, field := range fields {
				size += len(field)
			}
			c.mu.Lock()
			target := c.subs[id]
			var cleanup any = nostr.CloseEnvelope(id)
			if len(label) >= 4 && label[:4] == "NEG-" {
				target = c.neg[id]
				cleanup = [2]string{"NEG-CLOSE", id}
			}
			if target != nil && target.closeSent == nil &&
				(c.endpoint.pool.requiredSigner == nil || target.authGeneration == c.challengeChanged) {
				if target.queuedBytes+size > maxQueuedFrameBytes || len(target.frames) == cap(target.frames) {
					c.overflow(cleanup, target)
				} else {
					target.frames <- subFrame{label, fields, size}
					target.queuedBytes += size
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *connection) write(ctx context.Context, frame any) error {
	return c.writeFrame(ctx, frame, false, nil)
}

func (c *connection) writeRequest(ctx context.Context, frame any, admission *authAdmission) error {
	return c.writeFrame(ctx, frame, c.endpoint.pool.requiredSigner != nil, admission)
}

func (c *connection) writeFrame(ctx context.Context, frame any, requireAuth bool, admission *authAdmission) error {
	// A canceled caller waiting for the writer must not close the shared
	// socket. Only socket IO uses the connection-scoped failure watchdog.
	for {
		if requireAuth {
			if err := c.authenticate(ctx, c.endpoint.pool.requiredSigner); err != nil {
				return err
			}
		}
		select {
		case c.writeSlot <- struct{}{}:
		case <-c.ctx.Done():
			return c.disconnectError()
		case <-ctx.Done():
			return ctx.Err()
		}
		if !requireAuth {
			break
		}
		c.mu.Lock()
		if admission != nil && admission.authGeneration != nil && admission.authGeneration != c.challengeChanged {
			c.mu.Unlock()
			<-c.writeSlot
			return ErrAuthGenerationChanged
		}
		ready := c.authReadyLocked()
		if ready && admission != nil {
			admission.authGeneration = c.challengeChanged
		}
		c.mu.Unlock()
		if ready {
			break
		}
		// A new AUTH challenge arrived while waiting for the writer. Release
		// the slot before authenticating; the AUTH itself uses this writer.
		<-c.writeSlot
	}
	defer func() { <-c.writeSlot }()
	if c.ctx.Err() != nil {
		return c.disconnectError()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	wireCtx, cancel := context.WithTimeout(c.ctx, ioWatchdog)
	defer cancel()
	if err := wsjson.Write(wireCtx, c.socket, frame); err != nil {
		c.cancel()
		return fmt.Errorf("write relay %s: %w", c.endpoint.url, err)
	}
	return nil
}

func (c *connection) authReadyLocked() bool {
	if attempt := c.auth[c.challenge]; attempt != nil {
		select {
		case <-attempt.done:
			return attempt.err == nil
		default:
		}
	}
	return false
}

// Retry an explicit auth-required rejection, without invalidating a newer
// exchange already started by another operation on the same connection.
func (c *connection) retryAuth(ctx context.Context, admitted <-chan struct{}) error {
	c.mu.Lock()
	if admitted == c.challengeChanged {
		delete(c.auth, c.challenge)
		if c.endpoint.pool.requiredSigner != nil {
			c.advanceAuthGeneration()
		}
	}
	c.mu.Unlock()
	return c.authenticate(ctx, c.endpoint.pool.requiredSigner)
}

// advanceAuthGeneration is called with c.mu held. A REQ or NEG exchange
// admitted under the previous AUTH cannot complete under its replacement.
func (c *connection) advanceAuthGeneration() {
	close(c.challengeChanged)
	c.challengeChanged = make(chan struct{})
}

func (c *connection) disconnectError() error {
	<-c.done
	return c.err
}

func (c *connection) exchange(ctx context.Context, id nostr.ID, frame any) (nostr.OKEnvelope, error) {
	return c.exchangeWithAdmission(ctx, id, frame, nil)
}

func (c *connection) exchangeWithAdmission(ctx context.Context, id nostr.ID, frame any, admitted *<-chan struct{}) (nostr.OKEnvelope, error) {
	if err := ctx.Err(); err != nil {
		return nostr.OKEnvelope{}, err
	}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return nostr.OKEnvelope{}, c.disconnectError()
	}
	p := c.pending[id]
	leader := p == nil
	if leader {
		p = &pendingOK{done: make(chan struct{})}
		c.pending[id] = p
	}
	p.waiters++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if admitted != nil {
			*admitted = p.admission.authGeneration
		}
		p.waiters--
		if p.waiters == 0 && c.pending[id] == p {
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()
	if leader {
		// Concurrent callers publishing the very same event share its single OK.
		// Don't let the first caller cancel a write that another still needs.
		writeCtx := c.ctx
		if _, auth := frame.(nostr.AuthEnvelope); auth || c.endpoint.pool.requiredSigner != nil {
			// A dedicated authenticated worker must be able to cancel
			// waiting for a new challenge before its publication writes.
			writeCtx = ctx
		}
		var err error
		if _, auth := frame.(nostr.AuthEnvelope); auth {
			err = c.write(writeCtx, frame)
		} else {
			err = c.writeRequest(writeCtx, frame, &p.admission)
		}
		if err != nil {
			c.mu.Lock()
			if c.pending[id] == p {
				delete(c.pending, id)
				p.err = err
				close(p.done)
			}
			c.mu.Unlock()
		}
	}
	select {
	case <-p.done:
		return p.ack, p.err
	case <-ctx.Done():
		// An ACK already read wins over concurrent cancellation.
		select {
		case <-p.done:
			return p.ack, p.err
		default:
			return nostr.OKEnvelope{}, ctx.Err()
		}
	}
}

func (c *connection) authenticate(ctx context.Context, sign func(context.Context, *nostr.Event) error) error {
	ctx, cancel := context.WithTimeout(ctx, ioWatchdog)
	defer cancel()
	for {
		c.mu.Lock()
		challenge, changed := c.challenge, c.challengeChanged
		var attempt *authAttempt
		if challenge != "" {
			attempt = c.auth[challenge]
			if attempt == nil {
				authCtx, stop := context.WithTimeout(c.ctx, ioWatchdog)
				attempt = &authAttempt{done: make(chan struct{}), cancel: stop}
				c.auth[challenge] = attempt
				if !c.endpoint.pool.start(func() { c.signChallenge(authCtx, challenge, attempt, sign) }) {
					stop()
					attempt.err = context.Canceled
					close(attempt.done)
				}
			}
		}
		c.mu.Unlock()
		if attempt == nil {
			select {
			case <-changed:
				continue
			case <-c.done:
				return c.err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-changed:
			continue
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		case <-attempt.done:
			// A newer challenge observed while this exchange was outstanding
			// invalidates the old outcome for reissuing application frames.
			select {
			case <-changed:
				continue
			default:
				return attempt.err
			}
		}
	}
}

func (c *connection) signChallenge(ctx context.Context, challenge string, a *authAttempt, sign func(context.Context, *nostr.Event) error) {
	defer close(a.done)
	defer a.cancel()
	evt := nostr.Event{Kind: nostr.KindClientAuthentication, CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"relay", c.endpoint.url}, {"challenge", challenge}}}
	if err := sign(ctx, &evt); err != nil {
		a.err = fmt.Errorf("sign AUTH: %w", err)
		return
	}
	ack, err := c.exchange(ctx, evt.ID, nostr.AuthEnvelope{Event: evt})
	if err != nil {
		a.err = err
		return
	}
	if !ack.OK {
		a.err = fmt.Errorf("relay AUTH rejected: %s", ack.Reason)
	}
}

func (c *connection) subscribe(ctx context.Context, f nostr.Filter, receive func(*nostr.Event) bool) error {
	return c.subscribeFilters(ctx, []nostr.Filter{f}, nil, receive)
}

func (c *connection) subscribeFilters(ctx context.Context, filters []nostr.Filter, requested func(string, <-chan struct{}) bool, receive func(*nostr.Event) bool) error {
	id := fmt.Sprintf("sub:%d", c.nextID.Add(1))
	mailbox := &subMailbox{frames: make(chan subFrame, subscriptionBuffer)}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return c.disconnectError()
	}
	c.subs[id] = mailbox
	c.mu.Unlock()
	sendClose := false
	defer func() {
		c.mu.Lock()
		delete(c.subs, id)
		closeSent := mailbox.closeSent
		c.mu.Unlock()
		if closeSent != nil {
			// A replacement REQ must follow retirement of the old ID.
			select {
			case <-closeSent:
			case <-ctx.Done():
			case <-c.ctx.Done():
			}
			return
		}
		if sendClose && c.ctx.Err() == nil {
			cleanup, cancel := context.WithTimeout(c.ctx, ioWatchdog)
			defer cancel()
			_ = c.write(cleanup, nostr.CloseEnvelope(id))
		}
	}()
	if err := c.writeRequest(ctx, nostr.ReqEnvelope{SubscriptionID: id, Filters: filters}, &mailbox.authAdmission); err != nil {
		return err
	}
	sendClose = true
	if requested != nil && !requested(id, mailbox.authGeneration) {
		return nil
	}
	var eose bool
	for {
		frame, err := c.nextFrame(ctx, mailbox)
		if err != nil {
			if errors.Is(err, ErrSubscriptionOverflow) {
				return fmt.Errorf("subscription %s: %w", id, err)
			}
			return err
		}
		switch frame.label {
		case "CLOSED":
			sendClose = false
			return readClosed(id, frame.fields)
		case "EOSE":
			if !eose && !receive(nil) {
				return nil
			}
			eose = true
		case "EVENT":
			if evt := readMatchingEvent(frame.fields, filters...); evt != nil && !receive(evt) {
				return nil
			}
		}
	}
}

func (c *connection) nextFrame(ctx context.Context, mailbox *subMailbox) (subFrame, error) {
	if err := ctx.Err(); err != nil {
		return subFrame{}, err
	}
	select {
	case frame, ok := <-mailbox.frames:
		return c.takeFrame(mailbox, frame, ok)
	case <-mailbox.authGeneration:
		return subFrame{}, ErrAuthGenerationChanged
	case <-ctx.Done():
		return subFrame{}, ctx.Err()
	case <-c.done:
		// Preserve frames read before EOF, including an explicit CLOSED or overflow.
		select {
		case frame, ok := <-mailbox.frames:
			return c.takeFrame(mailbox, frame, ok)
		default:
			return subFrame{}, c.err
		}
	}
}

func (c *connection) takeFrame(mailbox *subMailbox, frame subFrame, ok bool) (subFrame, error) {
	if !ok {
		return subFrame{}, ErrSubscriptionOverflow
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	mailbox.queuedBytes -= frame.size
	if mailbox.authGeneration != nil && mailbox.authGeneration != c.challengeChanged {
		return subFrame{}, ErrAuthGenerationChanged
	}
	return frame, nil
}

func (c *connection) disconnected() bool { return c.ctx.Err() != nil }

var errPoolClosed = errors.New("relay pool closed")
