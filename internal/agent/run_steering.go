package agent

import (
	"context"
	"slices"
	"sync"
)

// RunSteeringControl belongs to one invocation. It can cancel only the child
// context of a tool batch whose entire planned work is declared interruptible.
type RunSteeringControl struct {
	mu    sync.Mutex
	batch *steeringToolBatch
}

type steeringToolBatch struct {
	cancel      context.CancelFunc
	tools       []string
	blocked     bool
	interrupted bool
}

func (c *RunSteeringControl) beginTools(ctx context.Context, executor ToolExecutor, calls []ToolCall) (context.Context, func()) {
	if c == nil {
		return ctx, func() {}
	}
	child, cancel := context.WithCancel(ctx)
	b := &steeringToolBatch{cancel: cancel}
	resolver, ok := executor.(toolTraitResolver)
	for _, call := range calls {
		b.tools = append(b.tools, call.Name)
		if !ok {
			b.blocked = true
			continue
		}
		traits, known := resolver.EffectiveTraits(call)
		if !known || traits.InterruptBehavior != ToolInterruptBehaviorCancel {
			b.blocked = true
		}
	}
	slices.Sort(b.tools)
	b.tools = slices.Compact(b.tools)
	c.mu.Lock()
	c.batch = b
	c.mu.Unlock()
	return child, func() {
		c.mu.Lock()
		if c.batch == b {
			c.batch = nil
		}
		c.mu.Unlock()
		cancel()
	}
}

func (c *RunSteeringControl) SteerNow() (string, []string) {
	if c == nil {
		return "unavailable", []string{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.batch
	if b == nil {
		return "idle", []string{}
	}
	if b.blocked {
		return "blocked", slices.Clone(b.tools)
	}
	if !b.interrupted {
		b.interrupted = true
		b.cancel()
	}
	return "interrupted", slices.Clone(b.tools)
}
