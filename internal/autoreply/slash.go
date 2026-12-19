// Package autoreply provides slash command routing and per-session turn
// serialisation for metiqd's inbound message handler.
package autoreply

import (
	"context"
	"sort"
	"strings"
	"sync"
)

// Command is a parsed slash command extracted from an incoming message.
type Command struct {
	// Name is the command word without the leading slash, lower-cased.
	Name string
	// Args are the whitespace-separated tokens after the command name.
	Args []string
	// RawText is the original, unmodified message text.
	RawText string
	// SessionID identifies the conversation/session (usually the sender pubkey).
	SessionID string
	// FromPubKey is the sender's Nostr public key.
	FromPubKey string
}

// Handler processes a slash command and returns a reply string.
// Returning a non-nil error causes the router to reply with a generic
// error message; the error itself is logged by the caller.
type Handler func(ctx context.Context, cmd Command) (string, error)

// Router dispatches "/" prefixed messages to registered Handler functions.
// It is safe for concurrent registration and dispatch.
type Router struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	watchers map[chan struct{}]struct{}
}

// NewRouter creates an empty Router.
func NewRouter() *Router {
	return &Router{handlers: make(map[string]Handler)}
}

// Register adds a handler for the given command name (without "/").
func (r *Router) Register(name string, h Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name = strings.ToLower(strings.TrimPrefix(name, "/"))
	_, exists := r.handlers[name]
	r.handlers[name] = h
	if !exists {
		for ch := range r.watchers {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

// Registered returns a sorted list of all registered command names.
func (r *Router) Registered() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.handlers))
	for k := range r.handlers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// WatchCommands subscribes before the caller reads its initial snapshot.
func (r *Router) WatchCommands() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	r.mu.Lock()
	if r.watchers == nil {
		r.watchers = make(map[chan struct{}]struct{})
	}
	r.watchers[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	}
}

// Parse attempts to parse a slash command from text.
// It returns nil if text does not start with "/".
func Parse(text string) *Command {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return nil
	}
	parts := strings.Fields(trimmed)
	if len(parts) == 0 {
		return nil
	}
	name := strings.ToLower(strings.TrimPrefix(parts[0], "/"))
	if name == "" {
		return nil
	}
	var args []string
	if len(parts) > 1 {
		args = parts[1:]
	}
	return &Command{
		Name:    name,
		Args:    args,
		RawText: trimmed,
	}
}

// Dispatch tries to handle cmd using a registered handler.
// It returns (reply, true, err) when a handler is found and invoked,
// or ("", false, nil) when the command name is not registered.
func (r *Router) Dispatch(ctx context.Context, cmd *Command) (reply string, handled bool, err error) {
	if cmd == nil {
		return "", false, nil
	}
	r.mu.RLock()
	h, ok := r.handlers[cmd.Name]
	r.mu.RUnlock()
	if !ok {
		return "", false, nil
	}
	reply, err = h(ctx, *cmd)
	return reply, true, err
}
