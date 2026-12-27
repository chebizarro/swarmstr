package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"metiq/internal/nostr/nipab"
	"metiq/internal/nostr/relaypool"
	nostruntime "metiq/internal/nostr/runtime"
)

// One pool per NIP-AB session: relay AUTH uses only the invitation key.
type memoryPairRelay struct {
	ctx      context.Context
	pool     *relaypool.Pool
	events   chan nostr.Event
	done     chan struct{}
	relays   []string
	cancel   context.CancelFunc
	terminal error
}

func (t *memoryPairRelay) Subscribe(start context.Context, urls []string, _ bool, filter nostr.Filter, auth nipab.SignAuth) (nipab.Link, error) {
	t.pool = relaypool.NewPool()
	t.pool.AuthRequiredHandler = func(_ context.Context, e *nostr.Event) error {
		var url, challenge string
		for _, tag := range e.Tags {
			if len(tag) != 2 {
				continue
			}
			switch tag[0] {
			case "relay":
				url = tag[1]
			case "challenge":
				challenge = tag[1]
			}
		}
		signed, err := auth(url, challenge)
		if err == nil {
			*e = signed
		}
		return err
	}
	// NIP-AB requires only ephemeral delivery. Treat NIP-11 as advisory
	// here: unlike memory replication the ceremony does not require
	// advertised protected storage or negentropy. WS frames prove admission.
	infoCtx, stopInfo := context.WithTimeout(start, 2*time.Second)
	var probes sync.WaitGroup
	for _, url := range urls {
		probes.Go(func() { _, _ = nostruntime.RelayInfo(infoCtx, url) })
	}
	probes.Wait()
	stopInfo()
	t.relays = urls

	ctx, cancel := context.WithCancel(t.ctx)
	t.cancel = cancel
	t.events, t.done = make(chan nostr.Event, 32), make(chan struct{})
	ready := make(chan struct{}, 1)
	signalReady := func() {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	events, closed := t.pool.SubscribeManyEphemeralWithHealth(ctx, t.relays, filter, nostr.SubscriptionOptions{Label: "memory-key-copy"}, func(_ string, h relaypool.SubscriptionHealth) {
		if h == relaypool.SubscriptionConnected {
			signalReady()
		}
	})
	go func() {
		defer close(t.done)
		defer close(t.events)
		for events != nil || closed != nil {
			select {
			case e, ok := <-events:
				if !ok {
					events = nil
					continue
				}
				select {
				case t.events <- e.Event:
					signalReady()
				case <-ctx.Done():
					return
				}
			case c, ok := <-closed:
				if !ok {
					closed = nil
					continue
				}
				// The pool classifies CLOSED and handles AUTH and reconnect; an
				// individual relay failure does not end a multi-relay ceremony.
				if !c.HandledAuth {
					t.terminal = errors.Join(t.terminal, c.Err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	select {
	case <-ready:
		return t, nil
	case <-t.done:
		t.Close()
		return nil, errors.Join(nipab.ErrTransport, t.terminal)
	case <-start.Done():
		t.Close()
		return nil, start.Err()
	}
}

func (t *memoryPairRelay) Publish(ctx context.Context, e nostr.Event) error {
	var rejected []error
	var timestampRejection string
	allTimestamp := true
	accepted := false
	for r := range t.pool.PublishMany(ctx, t.relays, e) {
		if r.Error == nil {
			accepted = true
			continue
		}
		rejected = append(rejected, r.Error)
		if r.Acknowledged && strings.HasPrefix(r.Message, "invalid: event creation date") {
			timestampRejection = r.Message
		} else {
			allTimestamp = false
		}
	}
	if accepted {
		return nil
	}
	// Re-sign only if every route explicitly rejected the timestamp. An
	// ambiguous transport failure could mean that the event was delivered.
	if allTimestamp && timestampRejection != "" {
		return &nipab.RelayRejection{Message: timestampRejection}
	}
	return errors.Join(nipab.ErrTransport, errors.Join(rejected...))

}
func (t *memoryPairRelay) Close() {
	t.cancel()
	t.pool.Close("pairing ended")
	<-t.done
}
