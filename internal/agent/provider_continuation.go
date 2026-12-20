package agent

import (
	"context"
	"encoding/json"
	"errors"
)

var errOpaqueContinuation = errors.New("provider continuation is unavailable or invalid")

// Opaque output never enters LLMMessage or ConversationMessage. It travels
// from an adapter to the tool loop and back through a private, per-loop context.
type opaqueContinuation struct {
	owner  ChatProvider // instance owns the endpoint, model and credential profile
	blocks []json.RawMessage
}

type opaqueToolBatch struct {
	continuation *opaqueContinuation
	calls        []ToolCall
}

type toolRoundState struct {
	batches    []opaqueToolBatch
	afterTools bool
	fallback   map[*FallbackChain]int
}

type toolRoundKey struct{}

func toolRound(ctx context.Context) *toolRoundState {
	s, _ := ctx.Value(toolRoundKey{}).(*toolRoundState)
	return s
}

// continuationBlocks joins private data with a still-valid visible tool batch.
// A partial batch (for example, after context trimming) must not be replayed.
func continuationBlocks(ctx context.Context, owner ChatProvider, messages []LLMMessage) (map[int][]json.RawMessage, error) {
	s := toolRound(ctx)
	if s == nil || len(s.batches) == 0 {
		return nil, nil
	}
	out := make(map[int][]json.RawMessage, len(s.batches))
	for _, b := range s.batches {
		if b.continuation.owner != owner {
			return nil, errOpaqueContinuation
		}
		found := false
		for i, msg := range messages {
			if msg.Role != "assistant" || len(msg.ToolCalls) != len(b.calls) {
				continue
			}
			if !sameToolBatch(msg.ToolCalls, b.calls) {
				continue
			}
			if found || i+len(b.calls) >= len(messages) {
				return nil, errOpaqueContinuation
			}
			for j, c := range b.calls {
				result := messages[i+1+j]
				if result.Role != "tool" || result.ToolCallID != c.ID {
					return nil, errOpaqueContinuation
				}
			}
			out[i] = b.continuation.blocks
			found = true
		}
		if !found {
			return nil, errOpaqueContinuation
		}
	}
	return out, nil
}

func sameToolBatch(a, b []ToolCall) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID == "" || a[i].ID != b[i].ID || a[i].Name != b[i].Name {
			return false
		}
		argsA, _ := json.Marshal(a[i].Args)
		argsB, _ := json.Marshal(b[i].Args)
		if string(argsA) != string(argsB) {
			return false
		}
	}
	return true
}
