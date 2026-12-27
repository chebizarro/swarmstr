// Package graphtrace is an opt-in, content-free timing probe for live graph RPCs.
package graphtrace

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

var output = startOutput()

func startOutput() chan string {
	if os.Getenv("METIQ_MEMORY_GRAPH_TRACE") != "1" {
		return nil
	}
	queue := make(chan string, 32)
	go func() {
		for line := range queue {
			log.Print(line)
		}
	}()
	return queue
}

type key struct{}
type sample struct {
	duration time.Duration
	calls    int
}

type Trace struct {
	received time.Time
	stages   map[string]sample
	order    []string
}

// Received is zero when the probe is off. Call it after the socket has read
// a complete message so idle time between requests is not attributed to RPCs.
func Received() time.Time {
	if output != nil {
		return time.Now()
	}
	return time.Time{}
}

// Attach starts a trace on the goroutine that owns the admitted request.
func Attach(ctx context.Context, received time.Time) context.Context {
	if received.IsZero() {
		return ctx
	}
	t := &Trace{received: received, stages: make(map[string]sample)}
	t.add("decode_admit", time.Since(received))
	return context.WithValue(ctx, key{}, t)
}

func Start(ctx context.Context, stage string) func() {
	if output == nil {
		return noop
	}
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return noop
	}
	start := time.Now()
	return func() { t.add(stage, time.Since(start)) }
}

func noop() {}

func (t *Trace) add(stage string, elapsed time.Duration) {
	v, ok := t.stages[stage]
	if !ok {
		t.order = append(t.order, stage)
	}
	t.stages[stage] = sample{v.duration + elapsed, v.calls + 1}
}

// Finish emits one line. Sub-stage timings are inclusive; do not sum them.
func Finish(ctx context.Context, responseBytes int, ok bool) {
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		var parts strings.Builder
		for _, stage := range t.order {
			s := t.stages[stage]
			parts.WriteString(" " + stage + "=" + s.duration.String())
		}
		line := fmt.Sprintf("memory_graph_rpc elapsed=%s bytes=%d write_ok=%t visibility_calls=%d workspace_checks=%d storage_calls=%d%s", time.Since(t.received), responseBytes, ok,
			t.stages["visibility"].calls, t.stages["workspace"].calls, t.stages["storage"].calls, parts.String())
		select {
		case output <- line:
		default: // Diagnostics must never hold up a response.
		}
	}
}
