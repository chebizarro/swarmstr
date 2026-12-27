package hooks

import (
	"context"
	"time"

	"metiq/internal/plugins/registry"
)

func (i *HookInvoker) EmitBeforeToolCall(ctx context.Context, event BeforeToolCallEvent) (*BeforeToolCallResult, error) {
	result, err := i.Emit(ctx, registry.HookBeforeToolCall, event, EmitOptions{StopOnReject: true, HandlerTimeout: DefaultHookTimeout})
	out := &BeforeToolCallResult{Approved: true}
	if result != nil {
		out.Approved = !result.Rejected
		out.RejectionReason = result.RejectReason
		args := cloneMap(event.Args)
		for _, mutation := range result.Mutations {
			if direct, ok := asMap(mutation["mutated_args"]); ok {
				args = MergeMap(args, direct)
			}
			if direct, ok := asMap(mutation["args"]); ok {
				args = MergeMap(args, direct)
			}
		}
		if len(args) > 0 {
			out.MutatedArgs = args
		}
	}
	return out, err
}
func (i *HookInvoker) EmitAfterToolCall(ctx context.Context, event AfterToolCallEvent) (*EmitResult, error) {
	return i.Emit(ctx, registry.HookAfterToolCall, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
}
func (i *HookInvoker) EmitMessageReceived(ctx context.Context, event MessageReceivedEvent) (*EmitResult, error) {
	return i.Emit(ctx, registry.HookMessageReceived, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
}
func (i *HookInvoker) EmitMessageSending(ctx context.Context, event MessageSendingEvent) (*MessageSendingResult, error) {
	result, err := i.Emit(ctx, registry.HookMessageSending, event, EmitOptions{StopOnReject: true, HandlerTimeout: DefaultHookTimeout})
	out := &MessageSendingResult{Text: event.Text}
	if result != nil {
		out.Reject = result.Rejected
		out.Reason = result.RejectReason
		for _, mutation := range result.Mutations {
			if text, ok := mutation["text"].(string); ok {
				out.Text = text
			}
			if text, ok := mutation["reply_text"].(string); ok {
				out.Text = text
			}
			out.Mutation = MergeMap(out.Mutation, mutation)
		}
	}
	return out, err
}
func (i *HookInvoker) EmitMessageSent(ctx context.Context, event MessageSentEvent) (*EmitResult, error) {
	return i.Emit(ctx, registry.HookMessageSent, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
}
func DurationMillis(start time.Time) int64 {
	if start.IsZero() {
		return 0
	}
	return time.Since(start).Milliseconds()
}

func (i *HookInvoker) EmitBeforeCompaction(ctx context.Context, event BeforeCompactionEvent) (BeforeCompactionResult, error) {
	result, err := i.Emit(ctx, registry.HookBeforeCompaction, event, EmitOptions{StopOnReject: !event.Forced})
	var out BeforeCompactionResult
	if result != nil {
		out.Reject, out.Reason = result.Rejected, result.RejectReason
		out.Annotation, _ = result.Mutation["annotation"].(string)
	}
	return out, err
}

func (i *HookInvoker) EmitAfterCompaction(ctx context.Context, event AfterCompactionEvent) error {
	_, err := i.Emit(context.WithoutCancel(ctx), registry.HookAfterCompaction, event, EmitOptions{})
	return err
}

func (i *HookInvoker) EmitAgentTurnPrepare(ctx context.Context, event AgentTurnPrepareEvent) ([]AgentTurnPrepareResult, error) {
	result, err := i.Emit(ctx, registry.HookAgentTurnPrepare, event, EmitOptions{StopOnReject: true})
	if result == nil {
		return nil, err
	}
	if result.Rejected {
		return []AgentTurnPrepareResult{{Reject: true, Reason: result.RejectReason}}, err
	}
	out := make([]AgentTurnPrepareResult, 0, len(result.Mutations))
	for _, mutation := range result.Mutations {
		prepend, _ := mutation["prependContext"].(string)
		appendContext, _ := mutation["appendContext"].(string)
		out = append(out, AgentTurnPrepareResult{PrependContext: prepend, AppendContext: appendContext})
	}
	return out, err
}

func (i *HookInvoker) OnBeforeAgentStart(ctx context.Context, event BeforeAgentStartEvent) (bool, string, error) {
	r, err := i.Emit(ctx, registry.HookBeforeAgentStart, event, EmitOptions{StopOnReject: true, HandlerTimeout: DefaultHookTimeout})
	if r == nil {
		return false, "", err
	}
	return r.Rejected, r.RejectReason, err
}
func (i *HookInvoker) AfterToolCall(ctx context.Context, event AfterToolCallEvent) error {
	_, err := i.EmitAfterToolCall(ctx, event)
	return err
}
func (i *HookInvoker) OnAgentEnd(ctx context.Context, event AgentEndEvent) error {
	_, err := i.Emit(ctx, registry.HookAgentEnd, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
	return err
}
func (i *HookInvoker) OnSessionStart(ctx context.Context, event SessionStartEvent) error {
	_, err := i.Emit(ctx, registry.HookSessionStart, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
	return err
}
func (i *HookInvoker) OnSessionEnd(ctx context.Context, event SessionEndEvent) error {
	_, err := i.Emit(ctx, registry.HookSessionEnd, event, EmitOptions{HandlerTimeout: DefaultHookTimeout})
	return err
}
