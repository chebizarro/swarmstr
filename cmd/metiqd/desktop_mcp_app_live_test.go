package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"metiq/internal/gateway/methods"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/pkg/metiqclient"
)

const desktopMcpURI = "ui://clock/view"
const desktopMcpHTML = "<!doctype html><title>Descriptor Clock</title><p>Clock</p>"

func desktopMcpAppClock(t *testing.T) (string, func() int32) {
	var calls atomic.Int32
	server := sdk.NewServer(&sdk.Implementation{Name: "clock", Version: "1"}, nil)
	server.AddResource(&sdk.Resource{URI: desktopMcpURI, Name: "clock", MIMEType: "text/html;profile=mcp-app"},
		func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: desktopMcpURI, MIMEType: "text/html;profile=mcp-app", Text: desktopMcpHTML}}}, nil
		})
	sdk.AddTool(server, &sdk.Tool{Name: "show", Meta: sdk.Meta{"ui": map[string]any{"resourceUri": desktopMcpURI}}},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			calls.Add(1)
			return nil, map[string]any{"result": "12:00 UTC"}, nil
		})
	httpServer := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	return httpServer.URL, calls.Load
}

func checkDesktopMcpAppLive(t *testing.T, ctx context.Context, client *metiqclient.Client,
	sub *metiqclient.Subscription, view gatewayws.McpAppViewCreatedPayload, count func() int32) {
	t.Helper()
	if build := os.Getenv("METIQ_W98_EXPECT_BUILD"); build != "" && client.Features().ServerVersion != build {
		t.Fatalf("hello build %q; want %q", client.Features().ServerVersion, build)
	}
	call := func(method string, params map[string]any, out any) json.RawMessage {
		t.Helper()
		if !slices.Contains(client.Features().Methods, method) {
			t.Fatalf("missing advertised %s", method)
		}
		result, err := client.Call(ctx, method, setupParams(t, params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if out != nil && json.Unmarshal(result, out) != nil {
			t.Fatalf("invalid %s result: %s", method, result)
		}
		return result
	}
	if view.ViewID == "" || view.SessionKey != "contract-live" || view.ServerName != "clock" || view.ToolName != "show" || count() != 1 {
		t.Fatalf("missing descriptor-based view: %+v (calls %d)", view, count())
	}
	ref := func(id string) map[string]any { return map[string]any{"sessionKey": view.SessionKey, "viewId": id} }
	var rendered struct {
		HTML                                          string `json:"html"`
		ExpiresAtMs                                   int64
		MessageSupported, UpdateModelContextSupported bool
		ToolResultPayload                             struct{ StructuredContent map[string]any }
	}
	call(methods.MethodMcpAppView, ref(view.ViewID), &rendered)
	if rendered.HTML != desktopMcpHTML || rendered.ExpiresAtMs != view.ExpiresAtMs || !rendered.MessageSupported ||
		!rendered.UpdateModelContextSupported || rendered.ToolResultPayload.StructuredContent["result"] != "12:00 UTC" {
		t.Fatalf("descriptor result was not preserved: %+v", rendered)
	}
	for _, method := range []string{methods.MethodMcpAppListTools, methods.MethodMcpAppListResources, methods.MethodMcpAppListResourceTpls} {
		call(method, ref(view.ViewID), nil)
	}
	params := ref(view.ViewID)
	params["uri"] = desktopMcpURI
	if result := call(methods.MethodMcpAppReadResource, params, nil); !strings.Contains(string(result), "Descriptor Clock") {
		t.Fatal("readResource did not return the app document")
	}
	params = ref(view.ViewID)
	params["content"] = []map[string]string{{"type": "text", "text": "clock selection"}}
	call(methods.MethodMcpAppUpdateModelContext, params, nil)

	var snapshot struct {
		Widgets []struct {
			Revision   int
			InstanceID string
		}
	}
	call("board.widget.put", map[string]any{"sessionKey": view.SessionKey, "name": "clock", "content": map[string]any{"kind": "mcp-app", "viewId": view.ViewID}}, &snapshot)
	if len(snapshot.Widgets) != 1 {
		t.Fatalf("expected one board widget: %+v", snapshot)
	}
	widget := snapshot.Widgets[0]
	var ro struct{ ViewID string }
	call("board.widget.appView", map[string]any{"sessionKey": view.SessionKey, "name": "clock", "revision": widget.Revision, "instanceId": widget.InstanceID}, &ro)
	call(methods.MethodMcpAppView, ref(ro.ViewID), &rendered)
	if rendered.MessageSupported || rendered.UpdateModelContextSupported {
		t.Fatal("read-only board view advertised writes")
	}
	for method, args := range map[string]map[string]any{
		methods.MethodMcpAppCallTool: {"toolName": "show"}, methods.MethodMcpAppUpdateModelContext: {"content": []string{"denied"}},
	} {
		args["sessionKey"], args["viewId"] = view.SessionKey, ro.ViewID
		if _, err := client.Call(ctx, method, setupParams(t, args)); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("%s allowed read-only request: %v", method, err)
		}
	}
	params = ref(view.ViewID)
	params["toolName"] = "show"
	raw := setupParams(t, params)
	done := make(chan error, 1)
	go func() { _, err := client.Call(ctx, methods.MethodMcpAppCallTool, raw); done <- err }()
	for {
		select {
		case err := <-done:
			t.Fatalf("tool call finished before approval: %v", err)
		case <-ctx.Done():
			t.Fatal("no app approval reached the inbox")
		case event, ok := <-sub.Events:
			if !ok {
				t.Fatal("app subscription closed")
			}
			if event.Name != gatewayws.EventExecApprovalRequested {
				continue
			}
			var request gatewayws.ExecApprovalRequestedPayload
			if err := json.Unmarshal(event.Payload, &request); err != nil {
				t.Fatal(err)
			}
			if request.Command != `MCP app tool "show" on "clock"` {
				continue
			}
			if count() != 1 || request.AllowAlwaysAvailable {
				t.Fatal("tool ran without a one-shot approval")
			}
			var pending []struct{ ID string }
			call("exec.approval.list", map[string]any{}, &pending)
			if !slices.ContainsFunc(pending, func(p struct{ ID string }) bool { return p.ID == request.ID }) {
				t.Fatal("app approval missing from the inbox")
			}
			call("exec.approval.resolve", map[string]any{"id": request.ID, "decision": "approve"}, nil)
			select {
			case err := <-done:
				if err != nil || count() != 2 {
					t.Fatalf("approved call: %d invocations, %v", count(), err)
				}
			case <-ctx.Done():
				t.Fatal("approved call did not finish")
			}
			return
		}
	}
}
