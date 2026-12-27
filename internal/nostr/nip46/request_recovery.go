package nip46

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// RequestRecovery retains one correlated request across unsuccessful attempts.
// The owner supplies work in durable order and never uses a reply timeout as
// completion. Other uses of Client retain their usual caller deadlines.
type RequestRecovery struct {
	ready  chan struct{}
	gate   chan struct{}
	resend chan struct{}
	mu     sync.Mutex
	active bool
	status RequestRecoveryStatus
	now    func() time.Time
	timer  func(time.Duration) (<-chan time.Time, func())
	jitter func(time.Duration) time.Duration
}

type RequestRecoveryStatus struct {
	Reachable  bool
	LastReply  time.Time
	NextResend time.Time
}

type requestRecoveryKey struct{}

func (c *Client) RequestRecovery() *RequestRecovery {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recovery == nil {
		c.recovery = &RequestRecovery{
			gate: make(chan struct{}, 1), resend: make(chan struct{}, 1), ready: make(chan struct{}, 1), now: time.Now,
			timer: func(d time.Duration) (<-chan time.Time, func()) {
				t := time.NewTimer(d)
				return t.C, func() { t.Stop() }
			},
			jitter: func(d time.Duration) time.Duration { return d - d/5 + rand.N(d/5+1) },
		}
	}
	return c.recovery
}

func (r *RequestRecovery) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestRecoveryKey{}, r)
}

func (r *RequestRecovery) Status() RequestRecoveryStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Resend wakes the active request only. It never creates another request.
func (r *RequestRecovery) Resend() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active {
		select {
		case r.resend <- struct{}{}:
		default:
		}
	}
}

// Ready notifies the worker after the response REQ reaches EOSE. This
// also gives it a chance to resume held work when there was no request active.
func (r *RequestRecovery) Ready() <-chan struct{} { return r.ready }

func (r *RequestRecovery) reconnected() {
	r.Resend()
	select {
	case r.ready <- struct{}{}:
	default:
	}
}

func (r *RequestRecovery) acquire(ctx, client context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-client.Done():
		return client.Err()
	case r.gate <- struct{}{}:
		return nil
	}
}

func (r *RequestRecovery) release() { <-r.gate }

func (r *RequestRecovery) received() {
	r.mu.Lock()
	r.status.Reachable, r.status.LastReply = true, r.now()
	r.mu.Unlock()
}

func (r *RequestRecovery) wait(ctx context.Context, send func() error, replies <-chan Response) (Response, error) {
	r.mu.Lock()
	r.active = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active = false
		r.status.NextResend = time.Time{}
		select {
		case <-r.resend:
		default:
		}
		r.mu.Unlock()
	}()
	received := func(reply Response) (Response, error) {
		r.received()
		return reply, nil
	}
	delay := 30 * time.Second
	for ctx.Err() == nil {
		select {
		case reply := <-replies:
			return received(reply)
		default:
		}
		err := send()
		wait := r.jitter(delay)
		r.mu.Lock()
		if err != nil {
			r.status.Reachable = false
		}
		r.status.NextResend = r.now().Add(wait)
		r.mu.Unlock()
		tick, stop := r.timer(wait)
		select {
		case <-ctx.Done():
		case reply := <-replies:
			stop()
			return received(reply)
		case <-r.resend:
		case <-tick:
			r.mu.Lock()
			r.status.Reachable = false
			r.mu.Unlock()
			delay = min(2*delay, 15*time.Minute)
		}
		stop()
	}
	return Response{}, ctx.Err()
}
