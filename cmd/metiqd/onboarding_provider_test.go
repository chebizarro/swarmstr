package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	gatewayws "metiq/internal/gateway/ws"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

type onboardingChatStub func(context.Context, []agent.LLMMessage, []agent.ToolDefinition, agent.ChatOptions) (*agent.LLMResponse, error)

func (fn onboardingChatStub) Chat(ctx context.Context, msgs []agent.LLMMessage, tools []agent.ToolDefinition, opts agent.ChatOptions) (*agent.LLMResponse, error) {
	return fn(ctx, msgs, tools, opts)
}

func TestSetupLiveProviderBindsPreparedRevision(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts, _, _ := testOnboardingOptions(t)
	build := agent.BuildSetupProbe
	opts.BuildProviderProbe = func(model string, override agent.ProviderOverride) (agent.ChatProvider, error) {
		return build(model, override)
	}
	svc, token, err := openOnboardingService(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx = gatewayws.ContextWithConnectionID(gatewayws.ContextWithLocalConnection(ctx, true), "live-probe-test")
	h := newControlRPCHandler(controlRPCDeps{onboarding: svc})
	call := func(ctx context.Context, method string, req any) map[string]any {
		t.Helper()
		res, err := callSetup(t, h, ctx, method, req, nil)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return res.Result.(map[string]any)
	}
	call(ctx, methods.MethodSetupAuthStart, methods.SetupAuthStartRequest{SetupToken: token, Mode: "generate"})
	prepare := func(model string) string {
		t.Helper()
		return call(ctx, methods.MethodSetupPrepareStart, methods.SetupPrepareStartRequest{
			SetupToken: token, ReadRelays: []string{"wss://fixture.invalid"}, WriteRelays: []string{"wss://fixture.invalid"}, WorkspaceDir: t.TempDir(),
			Providers: state.ProvidersConfig{"openai": {APIKey: "fixture-key", Model: model}},
		})["revision"].(string)
	}
	resultSchema, err := contractfixture.Schema("SetupVerifyResult")
	if err != nil {
		t.Fatal(err)
	}
	verifyReq := methods.SetupVerifyRequest{SetupToken: token, ProviderCheck: "live"}
	verify := func(callCtx context.Context, revision, status, code string) map[string]any {
		t.Helper()
		res := call(callCtx, methods.MethodSetupVerify, verifyReq)
		got := res["providerCheck"].(*methods.SetupProviderCheckResult)
		if got.Status != status || got.Code != code || got.Revision != revision || res["ready"] != (status == "passed") {
			t.Fatalf("unexpected result: %+v (ready=%v)", got, res["ready"])
		}
		encoded := setupParams(t, res)
		var wire any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		if err := resultSchema.Validate(wire); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "fixture-key") {
			t.Fatal("provider credential leaked")
		}
		return res
	}
	revision := prepare("gpt-fixture")
	calls := 0
	build = func(model string, override agent.ProviderOverride) (agent.ChatProvider, error) {
		if model != "gpt-fixture" || override.APIKey != "fixture-key" {
			t.Fatal("wrong prepared credentials or model")
		}
		return onboardingChatStub(func(_ context.Context, msgs []agent.LLMMessage, tools []agent.ToolDefinition, opts agent.ChatOptions) (*agent.LLMResponse, error) {
			calls++
			if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Content != "Reply with OK." || len(tools) != 0 || opts.MaxTokens != 16 {
				t.Fatal("live probe is not bounded and isolated")
			}
			return &agent.LLMResponse{Content: "OK"}, nil
		}), nil
	}
	if res := call(ctx, methods.MethodSetupVerify, methods.SetupTokenRequest{SetupToken: token}); res["ready"] != true || res["providerCheck"] != nil || calls != 0 {
		t.Fatal("legacy verify ran a live probe")
	}
	verify(ctx, revision, "passed", "")
	verify(ctx, revision, "passed", "")
	if calls != 1 {
		t.Fatalf("one live call expected, got %d", calls)
	}
	reopened, _, err := openOnboardingService(opts)
	if err != nil {
		t.Fatal(err)
	}
	detected, err := reopened.Detect(token)
	if err != nil || detected["providerCheck"] == nil {
		t.Fatalf("live result not durable: %v", err)
	}

	unsupported := prepare("echo")
	if unsupported == revision {
		t.Fatal("model change did not change prepared revision")
	}
	if call(ctx, methods.MethodSetupDetect, methods.SetupTokenRequest{SetupToken: token})["providerCheck"] != nil {
		t.Fatal("stale provider result survived preparation change")
	}
	build = agent.BuildSetupProbe
	verify(ctx, unsupported, "unsupported", "unsupported")
	failed := prepare("gpt-failure")
	build = func(string, agent.ProviderOverride) (agent.ChatProvider, error) {
		return onboardingChatStub(func(context.Context, []agent.LLMMessage, []agent.ToolDefinition, agent.ChatOptions) (*agent.LLMResponse, error) {
			return nil, errors.New("HTTP 401: fixture-key")
		}), nil
	}
	verify(ctx, failed, "failed", "auth")

	cancelled := prepare("gpt-cancelled")
	probeEntered := make(chan struct{})
	handlerDone := make(chan *methods.SetupProviderCheckResult, 1)
	build = func(string, agent.ProviderOverride) (agent.ChatProvider, error) {
		return onboardingChatStub(func(probeCtx context.Context, _ []agent.LLMMessage, _ []agent.ToolDefinition, _ agent.ChatOptions) (*agent.LLMResponse, error) {
			close(probeEntered)
			<-probeCtx.Done()
			// A provider returning success after cancellation must not grant readiness.
			return &agent.LLMResponse{Content: "OK"}, nil
		}), nil
	}
	runtime, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Path: "/ws", Token: token, ExactMethods: true,
		Methods: onboardingMethodNames, MethodDescriptors: methods.MethodDescriptors(onboardingMethodNames),
		HandleRequest: func(reqCtx context.Context, frame protocol.RequestFrame) (any, *protocol.ErrorShape) {
			in := gatewayControlRPCInbound(gatewayws.ControlPrincipal{}, frame)
			res, err := h.Handle(reqCtx, in)
			if err != nil {
				handlerDone <- nil
				return nil, mapGatewayWSError(err)
			}
			got := res.Result.(map[string]any)["providerCheck"].(*methods.SetupProviderCheckResult)
			handlerDone <- got
			return res.Result, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f := desktopFixture{t: t, ctx: ctx}
	c := f.dial("ws://"+runtime.Addr()+"/ws", metiqclient.Credentials{Token: token}, nil)
	rpcDone := make(chan error, 1)
	raw := setupParams(t, verifyReq)
	go func() { _, err := c.Call(ctx, methods.MethodSetupVerify, raw); rpcDone <- err }()
	select {
	case <-probeEntered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Also replace the prepared inputs while the old check is in flight.
	replacement := prepare("gpt-new")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-handlerDone:
		if got == nil || got.Status != "failed" || got.Code != "cancelled" || got.Revision != cancelled {
			t.Fatalf("unexpected cancelled result: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-rpcDone; err == nil {
		t.Fatal("disconnected socket received a live result")
	}
	got := call(ctx, methods.MethodSetupDetect, methods.SetupTokenRequest{SetupToken: token})
	if got["providerCheck"] != nil || got["revision"] != replacement {
		t.Fatal("cancelled old revision changed the current result")
	}
}
