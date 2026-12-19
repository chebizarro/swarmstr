// schema-seed prints reflection input for the curated v4 contract. Its
// output is not the contract: do not overwrite the reviewed schema with it.
package main

import (
	"encoding/json"
	"os"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
)

func main() {
	types := map[string]any{
		"ConnectParams": protocol.ConnectParams{}, "HelloOK": protocol.HelloOK{},
		"Request": protocol.RequestFrame{}, "Response": protocol.ResponseFrame{}, "Event": protocol.EventFrame{},
		"ChatStatus": ws.ChatStatusEvent{}, "ChatDelta": ws.ChatDeltaEvent{}, "ChatFinal": ws.ChatFinalEvent{}, "ChatAborted": ws.ChatAbortedEvent{}, "ChatError": ws.ChatErrorEvent{},
		"ApprovalRequested": ws.ExecApprovalRequestedPayload{}, "ApprovalResolved": ws.ExecApprovalResolvedPayload{},
		"ChatSend": methods.ChatSendRequest{}, "ChatHistory": methods.ChatHistoryRequest{}, "ChatAbort": methods.ChatAbortRequest{}, "SessionsList": methods.SessionsListRequest{},
		"ApprovalList": methods.ExecApprovalListRequest{}, "ApprovalResolve": methods.ExecApprovalResolveRequest{}, "PairCode": methods.DevicePairCodeRequest{},
		"NodeInvoke": methods.NodeInvokeRequest{}, "NodeProgress": methods.NodeInvokeProgressRequest{}, "NodeResult": methods.NodeResultRequest{}, "NodeEvent": methods.NodeEventRequest{},
		"NodePull": methods.NodePendingPullRequest{}, "NodeAck": methods.NodePendingAckRequest{},
	}
	schemas := make(map[string]*jsonschema.Schema, len(types))
	for name, value := range types {
		s, err := jsonschema.ForType(reflect.TypeOf(value), nil)
		if err != nil {
			panic(err)
		}
		schemas[name] = s
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(schemas); err != nil {
		panic(err)
	}
}
