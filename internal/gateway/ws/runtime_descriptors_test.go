package ws

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

func descriptorRuntime(descriptors ...protocol.MethodDescriptor) *Runtime {
	byName := make(map[string]protocol.MethodDescriptor, len(descriptors))
	for _, descriptor := range descriptors {
		byName[descriptor.Name] = descriptor
	}
	return &Runtime{opts: RuntimeOptions{ControlWriteLimitPerMin: 1}, methodDescriptors: byName}
}

func TestAdmitMethodEnforcesOperatorScopesAndNodeRole(t *testing.T) {
	r := descriptorRuntime(
		protocol.MethodDescriptor{Name: "read", Scope: protocol.MethodScopeOperatorRead},
		protocol.MethodDescriptor{Name: "write", Scope: protocol.MethodScopeOperatorWrite},
		protocol.MethodDescriptor{Name: "node", Scope: protocol.MethodScopeNode},
	)
	c := &client{}
	reader := ControlPrincipal{Authenticated: true, Role: "operator", Scopes: []string{protocol.MethodScopeOperatorRead}, ScopesEnforced: true}
	if shape := r.admitMethod(c, reader, "read"); shape != nil {
		t.Fatalf("read scope rejected: %+v", shape)
	}
	if shape := r.admitMethod(c, reader, "write"); shape == nil || shape.Message != "missing scope: operator.write" {
		t.Fatalf("write without scope should be rejected, got %+v", shape)
	}
	if shape := r.admitMethod(c, reader, "node"); shape == nil {
		t.Fatal("operator must not call node-scoped method")
	}
	unauthenticated := ControlPrincipal{Role: "operator"}
	if shape := r.admitMethod(c, unauthenticated, "write"); shape == nil || shape.Message != "authentication required" {
		t.Fatalf("unauthenticated write should be rejected, got %+v", shape)
	}
	if shape := r.admitMethod(c, unauthenticated, "read"); shape != nil {
		t.Fatalf("read should continue to downstream unauth policy, got %+v", shape)
	}
	node := ControlPrincipal{Authenticated: true, Role: "node", ScopesEnforced: true}
	if shape := r.admitMethod(c, node, "node"); shape != nil {
		t.Fatalf("authenticated node rejected: %+v", shape)
	}
	if shape := r.admitMethod(c, node, "read"); shape == nil {
		t.Fatal("node must not call operator-scoped method")
	}
}

func TestAdmitMethodEnforcesStartupAndControlWriteFlood(t *testing.T) {
	ready := false
	r := descriptorRuntime(
		protocol.MethodDescriptor{Name: "startup", Scope: protocol.MethodScopeOperatorRead, Startup: protocol.MethodStartupUnavailableUntilSidecars},
		protocol.MethodDescriptor{Name: "control", Scope: protocol.MethodScopeOperatorAdmin, ControlPlaneWrite: true},
	)
	r.opts.StartupReady = func() bool { return ready }
	principal := ControlPrincipal{Authenticated: true, Role: "operator", Scopes: defaultOperatorScopes(), ScopesEnforced: true}
	c := &client{}
	if shape := r.admitMethod(c, principal, "startup"); shape == nil || !shape.Retryable {
		t.Fatalf("startup method should be retryable unavailable, got %+v", shape)
	}
	ready = true
	if shape := r.admitMethod(c, principal, "startup"); shape != nil {
		t.Fatalf("ready startup method rejected: %+v", shape)
	}
	if shape := r.admitMethod(c, principal, "control"); shape != nil {
		t.Fatalf("first control write rejected: %+v", shape)
	}
	if shape := r.admitMethod(c, principal, "control"); shape == nil || !shape.Retryable {
		t.Fatalf("control write flood should be retryable unavailable, got %+v", shape)
	}
}

func TestEvaluateAuthUsesValidatedPairedDeviceToken(t *testing.T) {
	r := &Runtime{opts: RuntimeOptions{
		Token: "gateway-secret",
		ValidateDeviceToken: func(connect protocol.ConnectParams, token string) DeviceTokenDecision {
			if token != "paired-secret" {
				return DeviceTokenDecision{Reason: "device_token_mismatch", Code: "DEVICE_AUTH_TOKEN_MISMATCH"}
			}
			return DeviceTokenDecision{OK: true, Role: "operator", Scopes: []string{protocol.MethodScopeOperatorRead}, Subject: connect.Device.ID}
		},
	}}
	req := httptest.NewRequest("GET", "http://example/ws", nil)
	connect := protocol.ConnectParams{
		Role:   "operator",
		Scopes: []string{protocol.MethodScopeOperatorRead},
		Device: &protocol.ConnectDevice{ID: "device", PublicKey: "public", Signature: "signature"},
		Auth:   &protocol.ConnectAuth{DeviceToken: "paired-secret"},
	}
	decision := r.evaluateAuth(req, connect)
	if !decision.OK || decision.Method != "device-token" || !decision.ScopesEnforced || len(decision.Scopes) != 1 {
		t.Fatalf("unexpected paired-device decision: %+v", decision)
	}
	connect.Auth.DeviceToken = "revoked"
	decision = r.evaluateAuth(req, connect)
	if decision.OK || decision.Code != "DEVICE_AUTH_TOKEN_MISMATCH" {
		t.Fatalf("revoked token accepted: %+v", decision)
	}
}

func TestInternalMethodDescriptorIsDispatchableButNotAdvertised(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	publicNames := append([]string{}, methods.SupportedMethods()...)
	publicNames = append(publicNames, MethodEventsList, MethodEventsSubscribe, MethodEventsUnsubscribe)
	internal := methods.MethodDescriptor(methods.MethodNodeRunnerInventoryUpdate)
	r, err := Start(ctx, RuntimeOptions{
		Addr:                      "127.0.0.1:0",
		Methods:                   publicNames,
		MethodDescriptors:         methods.MethodDescriptors(publicNames),
		InternalMethodDescriptors: []protocol.MethodDescriptor{internal},
	})
	if err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	if !r.isMethodAllowed(internal.Name) {
		t.Fatalf("internal method %q is not dispatchable", internal.Name)
	}
	for _, name := range r.opts.Methods {
		if name == internal.Name {
			t.Fatalf("internal method %q leaked into advertised methods", internal.Name)
		}
	}
	for _, descriptor := range r.listMethodDescriptors() {
		if descriptor.Name == internal.Name {
			t.Fatalf("internal method %q leaked into advertised descriptors", internal.Name)
		}
	}
	node := ControlPrincipal{Authenticated: true, Role: "node", ScopesEnforced: true}
	if shape := r.admitMethod(&client{}, node, internal.Name); shape != nil {
		t.Fatalf("authenticated node rejected from internal method: %+v", shape)
	}
	operator := ControlPrincipal{Authenticated: true, Role: "operator", Scopes: defaultOperatorScopes(), ScopesEnforced: true}
	if shape := r.admitMethod(&client{}, operator, internal.Name); shape == nil {
		t.Fatal("operator must not call internal node-scoped method")
	}
}

func TestCoreMethodDescriptorsSatisfyRuntimeRegistry(t *testing.T) {
	names := append([]string{}, methods.SupportedMethods()...)
	names = append(names, MethodEventsList, MethodEventsSubscribe, MethodEventsUnsubscribe)
	if _, err := buildMethodDescriptors(methods.MethodDescriptors(names), buildAllowedMethods(names)); err != nil {
		t.Fatalf("production descriptor catalog rejected: %v", err)
	}
}

func TestBuildMethodDescriptorsRequiresCompleteValidMetadata(t *testing.T) {
	allNames := buildAllowedMethods([]string{"status"})
	descriptors := make([]protocol.MethodDescriptor, 0, len(allNames))
	for name := range allNames {
		descriptors = append(descriptors, protocol.MethodDescriptor{Name: name, Scope: protocol.MethodScopeOperatorRead})
	}
	if _, err := buildMethodDescriptors(descriptors, buildAllowedMethods([]string{"status"})); err != nil {
		t.Fatalf("complete descriptors rejected: %v", err)
	}
	if _, err := buildMethodDescriptors(descriptors[:len(descriptors)-1], buildAllowedMethods([]string{"status"})); err == nil {
		t.Fatal("missing descriptor should fail")
	}
	descriptors[0].Scope = "invalid"
	if _, err := buildMethodDescriptors(descriptors, buildAllowedMethods([]string{"status"})); err == nil {
		t.Fatal("invalid descriptor scope should fail")
	}
}

func TestChannelInvalidationMatchesStatusAdmission(t *testing.T) {
	method := methods.MethodChannelsStatus
	allowed := buildAllowedMethods([]string{method})
	descriptors, err := buildMethodDescriptors(methods.MethodDescriptors([]string{method}), map[string]struct{}{method: {}})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{allowedMethods: allowed, methodDescriptors: descriptors, clients: map[string]*client{}}
	for _, tc := range []struct {
		role, scope string
		want        bool
	}{
		{"operator", protocol.MethodScopeOperatorRead, true},
		{"operator", protocol.MethodScopeOperatorWrite, true},
		{"operator", protocol.MethodScopeOperatorSessionsRead, false},
		{"node", protocol.MethodScopeOperatorRead, false},
	} {
		c := &client{subscriptions: map[string]struct{}{}, eventQueue: make(chan any, 1), eventDone: make(chan struct{}),
			principal: ControlPrincipal{Authenticated: true, Role: tc.role, ScopesEnforced: true, Scopes: []string{tc.scope}}}
		c.addSubscriptions([]string{EventChannelsStatusChanged})
		r.clients["test"] = c
		r.Broadcast(EventChannelsStatusChanged, struct{}{})
		if got := len(c.eventQueue) == 1; got != tc.want {
			t.Errorf("%s %s: got event %v, want %v", tc.role, tc.scope, got, tc.want)
		}
	}
}

func TestPluginApprovalFanoutRequiresApprovalsScope(t *testing.T) {
	events := []string{EventPluginApprovalRequested, EventPluginApprovalResolved}
	r := &Runtime{clients: map[string]*client{}}
	for _, tc := range []struct {
		id, role, scope string
		auth            bool
	}{
		{"approver", "operator", protocol.MethodScopeOperatorApprovals, true},
		{"reader", "operator", protocol.MethodScopeOperatorRead, true},
		{"node", "node", protocol.MethodScopeOperatorApprovals, true},
		{"guest", "operator", protocol.MethodScopeOperatorApprovals, false},
	} {
		c := &client{subscriptions: map[string]struct{}{}, eventQueue: make(chan any, 2), eventDone: make(chan struct{}),
			principal: ControlPrincipal{Role: tc.role, Scopes: []string{tc.scope}, ScopesEnforced: true, Authenticated: tc.auth}}
		c.addSubscriptions(events)
		r.clients[tc.id] = c
	}
	for _, event := range events {
		if !slices.Contains(AllPushEvents, event) {
			t.Fatalf("%s not advertised", event)
		}
		r.Broadcast(event, map[string]any{"id": "fixture"})
	}
	for id, c := range r.clients {
		if id != "approver" {
			if len(c.eventQueue) != 0 {
				t.Fatalf("%s got a protected event", id)
			}
			continue
		}
		for _, event := range events {
			select {
			case frame := <-c.eventQueue:
				if frame.(map[string]any)["event"] != event {
					t.Fatalf("wrong event: %v", frame)
				}
			default:
				t.Fatalf("missing %s", event)
			}
		}
	}
}

// The first-run onboarding gateway exposes only setup.* and must start without
// descriptors for the built-in subscription methods (regression: it refused to
// start with "events.subscribe is missing a descriptor").
func TestExactMethodsRuntimeStartsWithOnlyListedMethods(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	names := []string{methods.MethodSetupDetect, methods.MethodSetupActivate}
	r, err := Start(ctx, RuntimeOptions{
		Addr:              "127.0.0.1:0",
		Methods:           names,
		MethodDescriptors: methods.MethodDescriptors(names),
		ExactMethods:      true,
	})
	if err != nil {
		t.Fatalf("start exact-method runtime: %v", err)
	}
	if !r.isMethodAllowed(methods.MethodSetupDetect) {
		t.Fatal("listed method not dispatchable")
	}
	for _, builtin := range []string{MethodEventsSubscribe, MethodEventsList, MethodSessionsSubscribe} {
		if r.isMethodAllowed(builtin) {
			t.Fatalf("built-in %q admitted on an exact-method runtime", builtin)
		}
	}
	if _, err := Start(ctx, RuntimeOptions{
		Addr:              "127.0.0.1:0",
		Methods:           names,
		MethodDescriptors: methods.MethodDescriptors(names),
	}); err == nil {
		t.Fatal("non-exact runtime must still require built-in descriptors")
	}
}

// A client that sends an observation right after receiving the previous
// observation's response must not be refused as "already pending": the
// per-connection slot is released before the response is written. The first
// observation's AfterResponse hook is held open until the second call
// returns, so the old ordering (release after AfterResponse) fails
// deterministically.
func TestSequentialObservationsAreNotRefused(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const method = "test.observe"
	gate := make(chan struct{})
	var first sync.Once
	r, err := Start(ctx, RuntimeOptions{
		Addr:              "127.0.0.1:0",
		Path:              "/ws",
		Token:             "tok",
		Methods:           []string{method},
		MethodDescriptors: []protocol.MethodDescriptor{{Name: method, Scope: protocol.MethodScopeOperatorRead, Observation: true}},
		ExactMethods:      true,
		HandleRequest: func(context.Context, protocol.RequestFrame) (any, *protocol.ErrorShape) {
			return map[string]any{"ok": true}, nil
		},
		AfterResponse: func(_ context.Context, frame protocol.RequestFrame, _ bool) {
			if frame.Method == method {
				first.Do(func() { <-gate })
			}
		},
	})
	if err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	client, err := metiqclient.Dial(ctx, metiqclient.Options{
		Endpoint:    "ws://" + r.listener.Addr().String() + "/ws",
		MinProtocol: protocol.MinProtocolVersion,
		MaxProtocol: protocol.CurrentProtocolVersion,
		Client:      metiqclient.ClientMetadata{ID: "cli", Version: "test", Platform: "test", Mode: "cli"},
		Role:        "operator",
		Credentials: func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: "tok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	if _, err := client.Call(ctx, method, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("first observation: %v", err)
	}
	if _, err := client.Call(ctx, method, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("observation sent after the previous response was refused: %v", err)
	}
	close(gate)
}
