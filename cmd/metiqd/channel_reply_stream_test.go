package main

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"metiq/internal/agent"
	"metiq/internal/gateway/channels"
	gatewayws "metiq/internal/gateway/ws"
)

func TestDraftReplyUsesProjectedDeltasAndOuterFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		ops := make(chan string, 8)
		dest := channels.DraftDestination{FinalRunes: 4000,
			Send: func(_ context.Context, text string) (channels.DeliveryReceipt, error) {
				ops <- text
				return channels.DeliveryReceipt{Status: channels.DeliveryDelivered, MessageID: "receipt"}, nil
			},
			Edit: func(_ context.Context, id, text string) error { ops <- id + ":" + text; return nil },
		}
		reply := channelReplyStream{draft: channels.NewDraftStreamController(ctx, dest, nil)}
		projection := gatewayws.NewRuntimeChatProjection(gatewayws.NewChatStream(nil, "run", "session", "agent"), nil, "agent")
		projection.ObserveDeltas(reply.draft.Delta)
		chunk := strings.Repeat("a", 1500)
		projection.LegacyDelta(chunk)
		projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Delta: chunk})
		if got := <-ops; !strings.HasSuffix(got, "\n"+chunk) {
			t.Fatalf("draft size = %d", len(got))
		}
		projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventStreamError})
		projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventAssistantDelta, Replace: true})
		if got := <-ops; got != "receipt:[Draft — incomplete]" {
			t.Fatalf("empty replacement = %q", got)
		}
		projection.HandleRuntimeEvent(agent.RuntimeEvent{Type: agent.RuntimeEventStreamEnd})
		if err := reply.sendText(ctx, nil, "guarded final"); err != nil {
			t.Fatal(err)
		}
		if got := <-ops; got != "receipt:guarded final" {
			t.Fatalf("terminal edit = %q", got)
		}
	})
}
