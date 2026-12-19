package main

import (
	"context"
	"log"

	pluginhooks "metiq/internal/plugins/hooks"
	pluginregistry "metiq/internal/plugins/registry"
)

// emitManagedSubagentHook receives only committed registry transitions. Task
// text, results and raw errors are deliberately not sent to plugin observers.
func emitManagedSubagentHook(ctx context.Context, invoker *pluginhooks.HookInvoker, record SubagentRecord) {
	base := pluginhooks.BaseEvent{SessionID: record.SessionID}
	var event pluginregistry.HookEvent
	var payload any
	switch record.Status {
	case "running":
		event = pluginregistry.HookSubagentSpawned
		payload = pluginhooks.SubagentSpawnedEvent{BaseEvent: base, RunID: record.RunID}
	case "done", "error":
		event = pluginregistry.HookSubagentEnded
		outcome := "ok"
		if record.Status == "error" {
			outcome = "error"
		}
		payload = pluginhooks.SubagentEndedEvent{BaseEvent: base, RunID: record.RunID, Outcome: outcome}
	default:
		return
	}
	// The terminal state already exists even if the originating worker was
	// canceled. Emit still enforces its normal per-handler deadline.
	if _, err := invoker.Emit(context.WithoutCancel(ctx), event, payload, pluginhooks.EmitOptions{HandlerTimeout: pluginhooks.DefaultHookTimeout}); err != nil {
		log.Printf("%s hook error run=%s: %v", event, record.RunID, err)
	}
}

func emitPluginMessageReceived(ctx context.Context, event pluginhooks.MessageReceivedEvent) {
	if controlHookInvoker == nil {
		return
	}
	if _, err := controlHookInvoker.EmitMessageReceived(ctx, event); err != nil {
		log.Printf("message_received hook error channel=%s session=%s err=%v", event.ChannelID, event.SessionID, err)
	}
}

func applyPluginMessageSending(ctx context.Context, event pluginhooks.MessageSendingEvent) (string, bool) {
	if controlHookInvoker == nil {
		return event.Text, true
	}
	result, err := controlHookInvoker.EmitMessageSending(ctx, event)
	if err != nil {
		log.Printf("message_sending hook error channel=%s session=%s err=%v", event.ChannelID, event.SessionID, err)
	}
	if result == nil {
		return event.Text, true
	}
	if result.Reject {
		return result.Reason, false
	}
	return result.Text, true
}

func emitPluginMessageSent(ctx context.Context, event pluginhooks.MessageSentEvent) {
	if controlHookInvoker == nil {
		return
	}
	if _, err := controlHookInvoker.EmitMessageSent(ctx, event); err != nil {
		log.Printf("message_sent hook error channel=%s session=%s err=%v", event.ChannelID, event.SessionID, err)
	}
}
