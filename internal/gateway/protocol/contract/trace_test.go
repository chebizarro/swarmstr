package contract_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/jsonschema-go/jsonschema"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	"metiq/pkg/metiqclient"
)

type traceStep struct {
	Side, Op, ID, Method, Event, Error, Session, Kind, Text, State, Role string
	Generation                                                           int
	Min, Max, Buffer, Pad, Count                                         int
	Scopes, Events                                                       []string
	Params, Payload                                                      json.RawMessage
	Terminal, Interrupted                                                bool
	Binary                                                               *string
}

func parseTrace(t *testing.T, data []byte) (map[int][]traceStep, []traceStep) {
	t.Helper()
	server := map[int][]traceStep{}
	var client []traceStep
	scan := bufio.NewScanner(bytes.NewReader(data))
	for line := 1; scan.Scan(); line++ {
		var step traceStep
		dec := json.NewDecoder(bytes.NewReader(scan.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&step); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		switch step.Side {
		case "server":
			server[step.Generation] = append(server[step.Generation], step)
		case "client":
			client = append(client, step)
		default:
			t.Fatalf("line %d: unknown trace side %q", line, step.Side)
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return server, client
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func serveTrace(ctx context.Context, ws *websocket.Conn, steps []traceStep, seen map[string]chan struct{}, native bool) error {
	methodsOnSocket := []string{}
	for _, s := range steps {
		if s.Op == "expect" && s.Method != "connect" {
			methodsOnSocket = append(methodsOnSocket, s.Method)
		}
	}
	ids := map[string]string{}
	descriptors := methods.MethodDescriptors(methodsOnSocket)
	for i := range descriptors {
		if descriptors[i].Name == "events.subscribe" && slices.Contains(methodsOnSocket, "node.pending.pull") {
			descriptors[i].Scope = protocol.MethodScopeNode
		}
	}
	for i, s := range steps {
		var err error
		switch s.Op {
		case "push":
			err = wsjson.Write(ctx, ws, map[string]any{"type": "event", "event": s.Event, "payload": s.Payload})
		case "expect":
			var req struct {
				Type, ID, Method string
				Params           json.RawMessage
			}
			err = func() error {
				kind, raw, err := ws.Read(ctx)
				if err != nil {
					return err
				}
				if s.Binary != nil {
					header, data, splitErr := protocol.SplitNodeArtifactFrame(raw)
					if kind != websocket.MessageBinary || splitErr != nil || string(data) != *s.Binary {
						return fmt.Errorf("invalid binary artifact fixture frame")
					}
					raw = header
				} else if kind != websocket.MessageText {
					return fmt.Errorf("request was not a text frame")
				}
				if native {
					if err := validateNativeRequest(raw, s.Method); err != nil {
						return err
					}
				}
				return json.Unmarshal(raw, &req)
			}()
			if err == nil {
				if req.Type != "req" || req.ID == "" || req.Method != s.Method || (s.Params != nil && !sameJSON(req.Params, s.Params)) {
					return fmt.Errorf("step %d: expected %s %s; got %s %s", i, s.Method, s.Params, req.Method, req.Params)
				}
				if _, exists := ids[s.ID]; s.ID == "" || exists {
					return fmt.Errorf("step %d: empty or duplicate fixture binding %q", i, s.ID)
				}
				ids[s.ID] = req.ID
				close(seen[s.ID])
			}
		case "hello":
			version := s.Max
			if version == 0 {
				version = 4
			}
			role := s.Role
			if role == "" {
				role = "operator"
			}
			p := map[string]any{"type": "hello-ok", "protocol": version, "server": map[string]any{"connId": "trace", "version": "fixture"},
				"features": map[string]any{"events": s.Events, "methods": methodsOnSocket, "methodDescriptors": descriptors, "chatHistoryDelta": s.Kind == "delta"},
				"auth":     map[string]any{"role": role, "scopes": s.Scopes},
				"snapshot": map[string]any{"presence": nil, "health": nil, "stateVersion": map[string]int{"presence": 0, "health": 0}, "uptimeMs": 0},
				"policy":   map[string]int{"maxPayload": 16 << 20, "maxBufferedBytes": 16 << 20, "tickIntervalMs": 30000}}
			if s.Pad > 0 {
				p["futurePadding"] = strings.Repeat("x", s.Pad)
			}
			if ids[s.ID] == "" {
				return fmt.Errorf("hello references unknown request %q", s.ID)
			}
			err = wsjson.Write(ctx, ws, map[string]any{"type": "res", "id": ids[s.ID], "ok": true, "payload": p})
		case "reply":
			if ids[s.ID] == "" {
				return fmt.Errorf("reply references unknown request %q", s.ID)
			}
			response := map[string]any{"type": "res", "id": ids[s.ID], "ok": s.Error == ""}
			if s.Error == "" {
				response["payload"] = s.Payload
			} else {
				response["error"] = map[string]any{"code": s.Error, "message": "trace rejection"}
			}
			err = wsjson.Write(ctx, ws, response)
		case "close":
			return ws.CloseNow()
		default:
			return fmt.Errorf("unknown server op %q", s.Op)
		}
		// An oversized hello deliberately makes the client close mid-write.
		if err != nil && !(s.Op == "hello" && s.Pad >= 16<<20) {
			return fmt.Errorf("step %d (%s): %w", i, s.Op, err)
		}
	}
	return nil
}

func validateNativeRequest(raw []byte, method string) error {
	var request any
	if err := json.Unmarshal(raw, &request); err != nil {
		return err
	}
	schema, err := contractfixture.Schema("Request")
	if err != nil {
		return err
	}
	if err := schema.Validate(request); err != nil {
		return fmt.Errorf("native request violated gateway schema: %w", err)
	}
	if method == "connect" {
		obj, _ := request.(map[string]any)
		params, _ := obj["params"].(map[string]any)
		if params["minProtocol"] != float64(4) || params["maxProtocol"] != float64(4) {
			return fmt.Errorf("native client did not request protocol [4,4]")
		}
	}
	return nil
}

func traceWantError(t *testing.T, want string, err error) {
	t.Helper()
	switch want {
	case "":
		if err == nil {
			return
		}
	case "protocol":
		if errors.Is(err, metiqclient.ErrProtocol) {
			return
		}
	case "indeterminate":
		if errors.Is(err, metiqclient.ErrIndeterminate) {
			return
		}
	case "read-limit":
		if err != nil && strings.Contains(err.Error(), "read limit") {
			return
		}
	default:
		var e *metiqclient.GatewayError
		if errors.As(err, &e) && e.Code == want {
			return
		}
	}
	t.Fatalf("want error %q, got %v", want, err)
}

type traceDeviceSigner struct{ key ed25519.PrivateKey }

func (s traceDeviceSigner) PublicKey(context.Context) (ed25519.PublicKey, error) {
	return s.key.Public().(ed25519.PublicKey), nil
}
func (s traceDeviceSigner) Sign(_ context.Context, data []byte) ([]byte, error) {
	return ed25519.Sign(s.key, data), nil
}

func runClientTrace(t *testing.T, path string, server map[int][]traceStep, steps []traceStep, native bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	next := 0
	observations := make(map[int]map[string]chan struct{}, len(server))
	for generation, script := range server {
		observations[generation] = map[string]chan struct{}{}
		for _, step := range script {
			if step.Op == "expect" {
				observations[generation][step.ID] = make(chan struct{})
			}
		}
	}
	type serverOutcome struct {
		generation int
		err        error
	}
	done := make(chan serverOutcome, len(server)+len(steps)+1)
	swift := ""
	if !native {
		swift = os.Getenv("METIQ_CONFORMANCE_SWIFT")
	}
	httpd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if swift != "" && r.URL.Path == "/seen" {
			generation, _ := strconv.Atoi(r.URL.Query().Get("generation"))
			seen := observations[generation][r.URL.Query().Get("id")]
			if seen == nil {
				http.NotFound(w, r)
				return
			}
			select {
			case <-seen:
				w.WriteHeader(http.StatusNoContent)
			case <-ctx.Done():
				http.Error(w, "fixture observation deadline", http.StatusGatewayTimeout)
			case <-r.Context().Done():
			}
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		mu.Lock()
		next++
		generation := next
		mu.Unlock()
		script, ok := server[generation]
		if !ok {
			done <- serverOutcome{generation, fmt.Errorf("unexpected generation")}
			return
		}
		err = serveTrace(ctx, conn, script, observations[generation], native || swift != "")
		if err == nil {
			// The client has to close the final scripted socket. Any extra
			// frame (in particular a replay) must fail before reporting success.
			_, tail, readErr := conn.Read(ctx)
			if readErr == nil {
				err = fmt.Errorf("unscripted client frame: %s", tail)
			} else if ctx.Err() != nil {
				err = fmt.Errorf("client did not close scripted socket: %w", ctx.Err())
			}
		}
		done <- serverOutcome{generation, err}
	}))
	defer func() { cancel(); httpd.Close() }()
	endpoint := "ws" + strings.TrimPrefix(httpd.URL, "http")
	if swift != "" {
		if !filepath.IsAbs(swift) {
			t.Fatal("Swift runner path must be absolute")
		}
		// Each restart boundary ends the first runner process. Only fixture
		// indices (not app state or generation-owned data) cross the boundary.
		run := func(start, end int) {
			out, err := exec.CommandContext(ctx, swift, "trace", endpoint, path, strconv.Itoa(start), strconv.Itoa(end)).CombinedOutput()
			if err != nil {
				select {
				case o := <-done:
					t.Logf("server generation %d: %v", o.generation, o.err)
				default:
				}
				t.Fatalf("Swift trace: %v\n%s", err, out)
			}
		}
		start := 0
		for i, step := range steps {
			if step.Op == "restart" {
				run(start, i)
				start = i + 1
			}
		}
		run(start, len(steps))
	} else if native {
		driveNativeTrace(t, ctx, endpoint, steps, observations)
	} else {
		driveGoTrace(t, ctx, endpoint, steps, observations)
	}
	for range server {
		select {
		case o := <-done:
			if o.err != nil {
				t.Fatalf("generation %d: %v", o.generation, o.err)
			}
		case <-ctx.Done():
			t.Fatalf("unfinished server trace: %v", ctx.Err())
		}
	}
	httpd.Close()
	mu.Lock()
	defer mu.Unlock()
	if next != len(server) {
		t.Fatalf("accepted %d sockets, expected %d", next, len(server))
	}

}

func driveGoTrace(t *testing.T, ctx context.Context, endpoint string, steps []traceStep,
	observations map[int]map[string]chan struct{}) {
	t.Helper()
	var c *metiqclient.Client
	var sub *metiqclient.Subscription
	var preview metiqclient.ChatPreview
	var previous *metiqclient.ChatHistory
	var first *metiqclient.Client
	type callOutcome struct {
		raw json.RawMessage
		err error
	}
	calls := map[string]<-chan callOutcome{}
	profiles := map[string]json.RawMessage{}
	var captureCancel context.CancelFunc
	var capture context.Context
	var captureOwner *metiqclient.Client
	var captureIDs struct {
		Node string `json:"node_id"`
		Run  string `json:"run_id"`
	}
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	generation := 0
	for i, s := range steps {
		switch s.Op {
		case "profileSave", "profileLoad", "profileRemove":
			checkProfileStep(t, profiles, s)
		case "restart":
			if c == nil || c.State().Err == nil || len(calls) != 0 {
				t.Fatal("restart requires a closed connection and no pending calls")
			}
			c, first, sub, previous = nil, nil, nil, nil
			preview = metiqclient.ChatPreview{}
			clear(profiles)
		case "capture":
			if capture != nil || c.Features().Role != "node" || json.Unmarshal(s.Params, &captureIDs) != nil ||
				captureIDs.Node == "" || captureIDs.Run == "" {
				t.Fatal("invalid fixture capture")
			}
			capture, captureCancel = context.WithCancel(ctx)
			captureOwner = c
			defer captureCancel()
		case "quitCapture":
			if capture == nil || capture.Err() != nil || captureOwner != c {
				t.Fatal("no active capture at Quit")
			}
			captureCancel()
			<-capture.Done()
			params, err := json.Marshal(methods.NodeResultRequest{
				NodeID: captureIDs.Node, RunID: captureIDs.Run, Status: "cancelled", Error: "cancelled",
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := c.Call(ctx, "node.invoke.result", params)
			traceWantError(t, "", err)
			checkCancelledCaptureReceipt(t, raw, captureIDs.Node, captureIDs.Run)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		case "dial":
			generation++
			role := s.Role
			if role == "" {
				role = "operator"
			}
			var signer metiqclient.DeviceSigner
			scopes := []string{"operator.read", "operator.admin", "operator.approvals", "operator.write"}
			if role == "node" {
				signer = traceDeviceSigner{ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))}
				scopes = nil
			}
			dial, err := metiqclient.Dial(ctx, metiqclient.Options{Endpoint: endpoint, MinProtocol: s.Min, MaxProtocol: s.Max, Role: role, Scopes: scopes, DeviceSigner: signer, Client: metiqclient.ClientMetadata{ID: "contract", Version: "test", Platform: "test", Mode: "cli"}, Credentials: func(context.Context) (metiqclient.Credentials, error) {
				return metiqclient.Credentials{Token: "trace"}, nil
			}})
			traceWantError(t, s.Error, err)
			if dial != nil {
				c = dial
				if first == nil {
					first = c
				}
				if c.Features().Role != role || !reflect.DeepEqual(c.Features().Scopes, s.Scopes) {
					t.Fatalf("step %d: wrong grants %v", i, c.Features().Scopes)
				}
			}
		case "subscribe":
			var err error
			sub, err = c.Subscribe(ctx, metiqclient.SubscriptionSpec{Events: s.Events, BufferSize: s.Buffer})
			if err != nil {
				t.Fatal(err)
			}
		case "start":
			ch := make(chan callOutcome, 1)
			calls[s.ID] = ch
			go func(client *metiqclient.Client) {
				raw, err := client.Call(ctx, s.Method, s.Params)
				ch <- callOutcome{raw, err}
			}(c)
		case "seen":
			gen := s.Generation
			if gen == 0 {
				gen = generation
			}
			observed := observations[gen][s.ID]
			if observed == nil {
				t.Fatalf("unknown observation %d:%s", gen, s.ID)
			}
			select {
			case <-observed:
			case <-ctx.Done():
				t.Fatalf("no server observation %d:%s", gen, s.ID)
			}
		case "await":
			select {
			case result := <-calls[s.ID]:
				delete(calls, s.ID)
				traceWantError(t, s.Error, result.err)
				if s.Payload != nil && !sameJSON(result.raw, s.Payload) {
					t.Fatalf("step %d: got %s, want %s", i, result.raw, s.Payload)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		case "call":
			var raw json.RawMessage
			var err error
			if s.Binary != nil {
				raw, err = c.UploadNodeArtifact(ctx, s.Params, []byte(*s.Binary))
			} else {
				raw, err = c.Call(ctx, s.Method, s.Params)
			}
			traceWantError(t, s.Error, err)
			if s.Payload != nil && !sameJSON(raw, s.Payload) {
				t.Fatalf("step %d: got %s, want %s", i, raw, s.Payload)
			}
		case "event":
			select {
			case ev, ok := <-sub.Events:
				if !ok || ev.Name != s.Event || s.Payload != nil && !sameJSON(ev.Payload, s.Payload) {
					t.Fatalf("step %d: unexpected event %+v", i, ev)
				}
				if s.Event == "chat" {
					decoded, err := metiqclient.DecodeChatEvent(ev)
					if err != nil {
						t.Fatal(err)
					}
					preview.Apply(decoded)
					if preview.Text != s.Text || preview.Terminal != s.Terminal || preview.Last.State != s.State {
						t.Fatalf("step %d: unexpected preview %+v", i, preview)
					}
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		case "history":
			got, err := c.ChatHistory(ctx, s.Session, previous)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != s.Kind || len(got.Messages) != s.Count {
				t.Fatalf("history %+v", got)
			}
			previous = &got
		case "interrupt":
			preview.Interrupt()
			if preview.Interrupted != s.Interrupted {
				t.Fatalf("unexpected interrupt state %+v", preview)
			}
		case "closed":
			select {
			case <-c.Done():
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if s.Error == "resync" && !errors.Is(c.State().Err, metiqclient.ErrResync) {
				t.Fatalf("expected resync: %+v", c.State())
			}
			if s.Error == "closed" && !errors.Is(c.State().Err, metiqclient.ErrClosed) {
				t.Fatalf("expected local close: %+v", c.State())
			}
			if s.Error == "overflow" && (!errors.Is(c.State().Err, metiqclient.ErrResync) || !errors.Is(c.State().Err, metiqclient.ErrOverflow)) {
				t.Fatalf("expected overflow/resync: %+v", c.State())
			}
		case "stale":
			_, err := first.Call(ctx, "sessions.list", nil)
			if err == nil {
				t.Fatal("old generation accepted new work")
			}
		case "close":
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unknown client op %q", s.Op)
		}
	}
}

func checkCancelledCaptureReceipt(t *testing.T, raw json.RawMessage, node, run string) {
	t.Helper()
	var receipt struct {
		OK bool
		methods.NodeResultRequest
	}
	if json.Unmarshal(raw, &receipt) != nil || !receipt.OK || receipt.RunID != run ||
		receipt.NodeID != node || receipt.Status != "cancelled" || receipt.Error != "cancelled" {
		t.Fatalf("invalid cancellation receipt: %s", raw)
	}
}

// Go is a schema reference here, not a third desktop profile store.
func checkProfileStep(t *testing.T, profiles map[string]json.RawMessage, s traceStep) {
	t.Helper()
	got := ""
	switch s.Op {
	case "profileSave":
		raw, err := contractfixture.Read("native-profile.schema.json")
		if err != nil {
			t.Fatal(err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		var row any
		if json.Unmarshal(s.Params, &row) != nil || resolved.Validate(row) != nil {
			got = "profile"
		} else {
			id := row.(map[string]any)["id"].(string)
			if previous := profiles[id]; previous != nil && !sameJSON(previous, s.Params) {
				got = "profile"
			} else {
				profiles[id] = s.Params
			}
		}
	case "profileLoad":
		row, ok := profiles[s.ID]
		if !ok {
			got = "profile-not-found"
		} else if !sameJSON(row, s.Payload) {
			t.Fatalf("profile load: want %s, got %s", s.Payload, row)
		}
	case "profileRemove":
		delete(profiles, s.ID)
	}
	if got != s.Error {
		t.Fatalf("%s: want %q, got %q", s.Op, s.Error, got)
	}
}

func TestGatewayClientBehaviourTraces(t *testing.T) {
	runBehaviourTraces(t, false)
}

func TestNativeGatewayClientBehaviourTraces(t *testing.T) {
	if os.Getenv("METIQ_CONFORMANCE_NATIVE") == "" {
		t.Skip("run scripts/client-conformance.sh c")
	}
	runBehaviourTraces(t, true)
}

func runBehaviourTraces(t *testing.T, native bool) {
	t.Helper()
	paths, err := filepath.Glob("../../../../docs/protocols/schema/gateway-v4/traces/*.jsonl")
	if err != nil || len(paths) == 0 {
		t.Fatalf("trace inventory: %v", err)
	}
	if !native && os.Getenv("METIQ_CONFORMANCE_SWIFT") != "" {
		paths = append(paths, "../../../../apps/macos/Tests/Fixtures/cancel-late-reply.jsonl")
	}
	for _, path := range paths {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".jsonl"), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			server, client := parseTrace(t, raw)
			runClientTrace(t, path, server, client, native)
		})
	}
}
