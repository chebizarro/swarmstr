package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/transcripts"
	"metiq/internal/gateway/ws"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

func TestMeetingTranscriptGatewayAdmission(t *testing.T) {
	archive, err := transcripts.Open(t.Context(), t.TempDir(), transcripts.DirectoryProvider{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"disabled", "configured", "anonymous"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg := state.ConfigDoc{}
			names := gatewayWSMethods(cfg)
			var a *transcripts.Archive
			if mode != "disabled" {
				names = methods.WithMeetingTranscriptMethods(names)
				a = archive
			}
			token := "transcript-test"
			if mode == "anonymous" {
				token = ""
			}
			rt, err := ws.Start(ctx, ws.RuntimeOptions{Addr: "127.0.0.1:0", Token: token, Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
				HandleRequest: meetingTranscriptGateway(a, func(context.Context, protocol.RequestFrame) (any, *protocol.ErrorShape) {
					return supportedMethods(cfg), nil
				})})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Shutdown(context.Background())
			for _, scope := range []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorSessionsRead} {
				c, err := metiqclient.Dial(ctx, metiqclient.Options{Endpoint: "ws://" + rt.Addr() + "/ws", Role: "operator", Scopes: []string{scope}, Client: metiqclient.ClientMetadata{ID: "transcript-test", Version: "test", Mode: "cli", Platform: "test"}, DeviceSigner: bootstrapFixtureSigner(19), Credentials: func(context.Context) (metiqclient.Credentials, error) {
					return metiqclient.Credentials{Token: token}, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				for _, name := range methods.WithMeetingTranscriptMethods(nil) {
					if slices.Contains(c.Features().Methods, name) != (mode != "disabled") {
						t.Errorf("%s advertisement: %s", mode, name)
					}
				}
				result, err := c.Call(ctx, methods.MethodTranscriptsStatus, json.RawMessage(`{}`))
				if mode == "configured" && scope == protocol.MethodScopeOperatorRead {
					if err != nil || !strings.Contains(string(result), `"latestTranscript":null`) {
						t.Fatalf("status: %s %v", result, err)
					}
				} else if err == nil {
					t.Fatalf("%s %s exposed archive: %s", mode, scope, result)
				}
			}
		})
	}
}
