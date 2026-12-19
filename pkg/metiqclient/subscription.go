package metiqclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	maxSubscriptions = 8
	maxEventBytes    = 1 << 20
	maxEventBuffer   = 32
)

// SubscriptionSpec selects advertised event names. BufferSize defaults to 32
// and must not exceed 32. Overflow ends the connection and requires resync.
type SubscriptionSpec struct {
	Events     []string
	BufferSize int
}

// Event is a gateway push, delivered in wire order. Payload belongs to the
// receiver. Seq and StateVersion are optional server-provided fencing data.
type Event struct {
	Name         string
	Payload      json.RawMessage
	Seq          *int64
	StateVersion *StateVersion
}

type StateVersion struct{ Presence, Health int }

// Subscription buffers ordered events, including those arriving before the
// subscribe acknowledgement. A reconnect requires a new subscription.
type Subscription struct {
	Events <-chan Event
	c      *Client
	events chan Event
	names  []string
	stop   func() bool // guarded by c.mu
	ended  bool
	err    error
}

// State distinguishes a closed subscription from an invalidated generation.
func (s *Subscription) State() ConnectionState {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if !s.c.state.Connected {
		return s.c.state
	}
	return ConnectionState{Connected: !s.ended, Err: s.err}
}

// Subscribe installs the stream before requesting it so callers can subscribe,
// fetch an authoritative snapshot, then drain the buffered events. Apply
// server-provided fences when available; otherwise use changes to invalidate
// and refetch the snapshot rather than assuming event/snapshot ordering.
// ctx governs the lifetime of the subscription as well as its acknowledgement.
func (c *Client) Subscribe(ctx context.Context, spec SubscriptionSpec) (*Subscription, error) {
	if spec.BufferSize == 0 {
		spec.BufferSize = maxEventBuffer
	}
	if spec.BufferSize < 1 || spec.BufferSize > maxEventBuffer {
		return nil, fmt.Errorf("events.subscribe: invalid buffer size")
	}
	if len(spec.Events) == 0 {
		return nil, fmt.Errorf("events.subscribe: events required")
	}
	var names []string
	for _, name := range spec.Events {
		name = strings.TrimSpace(name)
		if !slices.Contains(c.features.Events, name) {
			return nil, fmt.Errorf("events.subscribe: event %q not advertised", name)
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if err := c.acquire(ctx, c.subGate); err != nil {
		return nil, err
	}
	defer func() { <-c.subGate }()
	c.mu.Lock()
	if !c.state.Connected {
		err := c.state.Err
		c.mu.Unlock()
		return nil, err
	}
	if len(c.subs) == maxSubscriptions {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	fresh := c.unsharedLocked(names)
	ch := make(chan Event, spec.BufferSize)
	s := &Subscription{Events: ch, events: ch, c: c, names: names}
	c.subs[s] = struct{}{}
	c.mu.Unlock()

	if err := c.changeEvents(ctx, "events.subscribe", fresh); err != nil {
		var rejection *GatewayError
		if !errors.As(err, &rejection) {
			// No acknowledged subscription state to reconcile against.
			c.end(err, true)
		}
		c.mu.Lock()
		s.finishLocked(err)
		c.mu.Unlock()
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.state.Connected {
		return nil, c.state.Err
	}
	s.stop = context.AfterFunc(ctx, func() { _ = s.Close() })
	return s, nil
}

func (c *Client) changeEvents(ctx context.Context, method string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	params, _ := json.Marshal(map[string][]string{"events": names})
	payload, err := c.Call(ctx, method, params)
	if err != nil {
		return err
	}
	var ack struct{ Events *[]string }
	if json.Unmarshal(payload, &ack) != nil || ack.Events == nil {
		return fmt.Errorf("%s: %w: invalid event acknowledgement", method, ErrProtocol)
	}
	for _, name := range names {
		if slices.Contains(*ack.Events, name) != (method == "events.subscribe") {
			return fmt.Errorf("%s: %w: inconsistent event acknowledgement", method, ErrProtocol)
		}
	}
	return nil
}

// Close removes the local stream and unsubscribes names not used by other
// consumers. A failed unsubscribe invalidates the generation.
func (s *Subscription) Close() error {
	c := s.c
	// This bounds shutdown if the server fails to acknowledge; it never
	// substitutes for an acknowledgement on a healthy connection.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.acquire(ctx, c.subGate); err != nil {
		if c.State().Connected {
			c.end(err, true)
			return err
		}
		return nil
	}
	defer func() { <-c.subGate }()
	c.mu.Lock()
	if s.ended {
		c.mu.Unlock()
		return nil
	}
	s.finishLocked(ErrClosed)
	names := c.unsharedLocked(s.names)
	c.mu.Unlock()
	if err := c.changeEvents(ctx, "events.unsubscribe", names); err != nil {
		c.end(err, true)
		return err
	}
	return nil
}

func (s *Subscription) finishLocked(err error) {
	if s.ended {
		return
	}
	s.ended, s.err = true, err
	if s.stop != nil {
		s.stop()
	}
	delete(s.c.subs, s)
	close(s.events)
}

func (c *Client) unsharedLocked(names []string) []string {
	var result []string
	for _, name := range names {
		shared := false
		for sub := range c.subs {
			if slices.Contains(sub.names, name) {
				shared = true
				break
			}
		}
		if !shared {
			result = append(result, name)
		}
	}
	return result
}

func (c *Client) deliverLocked(f wireFrame) error {
	for sub := range c.subs {
		if !slices.Contains(sub.names, f.Event) {
			continue
		}
		if len(f.Payload) > maxEventBytes || len(sub.events) == cap(sub.events) {
			return fmt.Errorf("%w: %s", ErrOverflow, f.Event)
		}
		e := Event{Name: f.Event, Payload: slices.Clone(f.Payload)}
		if f.Seq != nil {
			seq := *f.Seq
			e.Seq = &seq
		}
		if f.StateVersion != nil {
			v := *f.StateVersion
			e.StateVersion = &v
		}
		sub.events <- e
	}
	return nil
}
