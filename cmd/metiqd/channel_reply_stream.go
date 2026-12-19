package main

import (
	"context"
	"log"
	"strings"

	"metiq/internal/agent/toolbuiltin"
	"metiq/internal/gateway/channels"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/plugins/registry"
)

type channelReplyStream struct {
	draft        *channels.DraftStreamController
	threadedSend func(context.Context, string) (channels.DeliveryReceipt, error)
}

func newChannelReplyStream(ctx context.Context, handle channels.Channel, threadID string, projection *gatewayws.RuntimeChatProjection) channelReplyStream {
	// Only ask the effective sender. Raw handles may bypass encryption or routing policy.
	effective, ok := handle.(*channels.ExtensionHandle)
	if !ok {
		return channelReplyStream{}
	}
	destination, ok := effective.DraftDestination(threadID)
	if !ok {
		return channelReplyStream{}
	}
	var reply channelReplyStream
	if threadID != "" {
		reply.threadedSend = destination.Send
	}
	if !controlHookInvoker.HasHandlers(registry.HookMessageSending) {
		reply.draft = channels.NewDraftStreamController(ctx, destination, func(text string) bool {
			// Attachment control syntax stays internal. Never send a draft around a
			// message_sending hook that can reject or redact the authoritative reply.
			text = strings.TrimSpace(text)
			return !strings.HasPrefix(text, toolbuiltin.MediaPrefix) && !strings.HasPrefix(toolbuiltin.MediaPrefix, text) && !controlHookInvoker.HasHandlers(registry.HookMessageSending)
		})
		projection.ObserveDeltas(reply.draft.Delta)
	}
	return reply
}

func (r channelReplyStream) discard(channelID, sessionID string) {
	if r.draft != nil {
		if _, err := r.draft.Finish("", false); err != nil {
			log.Printf("channel preview cleanup channel=%s session=%s err=%v", channelID, sessionID, err)
		}
	}
}

func (r channelReplyStream) sendText(ctx context.Context, handle channels.Channel, text string) error {
	if r.draft != nil {
		delivered, err := r.draft.Finish(text, !controlHookInvoker.HasHandlers(registry.HookMessageSending))
		if err != nil || delivered {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.threadedSend != nil {
		_, err := r.threadedSend(ctx, text)
		return err
	}
	return handle.Send(ctx, text)
}
