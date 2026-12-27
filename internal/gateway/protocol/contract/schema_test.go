package contract_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/jsonschema-go/jsonschema"
	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/nodepending"
	"metiq/internal/gateway/pluginapproval"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	"metiq/internal/gateway/ws"
)

func loadSchema(t *testing.T, def string) *jsonschema.Resolved {
	t.Helper()
	r, err := contractfixture.Schema(def)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func accepts(t *testing.T, r *jsonschema.Resolved, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(wire); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
}

type schemaEmitter func(string, any)

func (f schemaEmitter) Emit(name string, payload any) { f(name, payload) }

func TestGatewaySchemaServerEncoders(t *testing.T) {
	frame := loadSchema(t, "")
	emit := schemaEmitter(func(name string, payload any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		accepts(t, frame, protocol.EventFrame{Type: "event", Event: name, Payload: raw})
	})
	base := ws.NewChatStream(emit, "run", "session", "main")
	base.Status(ws.ChatPhaseStartingModel)
	base.Delta("", true)
	base.Final(ws.ChatAssistantMessage("ok"), nil, "model_text", true)
	ws.NewChatStream(emit, "run2", "session", "main").Aborted(nil, "context canceled", "canceled")
	ws.NewChatStream(emit, "run3", "session", "main").Error(nil, "timeout", ws.ChatErrorTimeout, nil, "timeout")
	projection := ws.NewRuntimeChatProjection(ws.NewChatStream(emit, "run4", "session", "main"), emit, "main")
	projection.RetryAttempt(2, 3, context.DeadlineExceeded)
	projection.Finish(agent.TurnResult{LocalModelMayStillBeFinishing: true}, context.Canceled)

	emit(ws.EventExecApprovalRequested, ws.ExecApprovalRequestedPayload{ID: "approval", TS: 1})
	emit(ws.EventExecApprovalResolved, ws.ExecApprovalResolvedPayload{ID: "approval", TS: 2, Decision: "deny"})
	emit(ws.EventPluginApprovalRequested, pluginapproval.Record{ID: "plugin-approval", Action: "network.fetch", CreatedAtMs: 1, ExpiresAtMs: 5, Status: pluginapproval.StatusPending})
	emit(ws.EventPluginApprovalResolved, pluginapproval.Record{ID: "plugin-approval", Action: "network.fetch", CreatedAtMs: 1, ExpiresAtMs: 5, Status: pluginapproval.StatusExpired, ResolvedAtMs: 5})
	emit(ws.EventNodeInvokeProgress, ws.NodeInvokeProgressPayload{InvokeID: "run", NodeID: "node", Seq: 1, TS: 3, Chunk: "progress"})
	queue := nodepending.New()
	pull, err := queue.Pull("node")
	if err != nil {
		t.Fatal(err)
	}
	accepts(t, loadSchema(t, "NodePullResult"), pull)
	record, err := queue.Enqueue(nodepending.EnqueueRequest{NodeID: "node", Command: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	action := record["queued"].(nodepending.Action)
	accepts(t, loadSchema(t, "NodePendingAction"), action)
	receipt, err := queue.Ack(nodepending.AckRequest{NodeID: "node", IDs: []string{action.ID}})
	if err != nil {
		t.Fatal(err)
	}
	accepts(t, loadSchema(t, "NodePendingReceipt"), receipt)
}

func TestGatewaySchemaLiveHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := ws.Start(ctx, ws.RuntimeOptions{Addr: "127.0.0.1:0", Token: "contract-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown(ctx)
	for _, strict := range []bool{true, false} {
		conn, _, err := websocket.Dial(ctx, "ws://"+r.Addr()+"/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		var challenge protocol.EventFrame
		if err := wsjson.Read(ctx, conn, &challenge); err != nil {
			t.Fatal(err)
		}
		accepts(t, loadSchema(t, "Challenge"), challenge)
		var payload struct{ Nonce string }
		if err := json.Unmarshal(challenge.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		auth := map[string]any{"nonce": payload.Nonce, "token": "contract-test"}
		if strict {
			auth["unexpected"] = true
		}
		req := map[string]any{"type": "req", "id": "connect", "method": "connect", "params": map[string]any{"minProtocol": 4, "maxProtocol": 4, "client": map[string]string{"id": "fixture", "version": "1", "platform": "test", "mode": "cli"}, "auth": auth}}
		schema := loadSchema(t, "")
		if strict {
			if err := schema.Validate(req); err == nil {
				t.Fatal("schema accepted an unknown auth member")
			}
		} else {
			accepts(t, schema, req)
		}
		if err := wsjson.Write(ctx, conn, req); err != nil {
			t.Fatal(err)
		}
		for {
			var out json.RawMessage
			if err := wsjson.Read(ctx, conn, &out); err != nil {
				t.Fatal(err)
			}
			var env protocol.ResponseFrame
			if err := json.Unmarshal(out, &env); err != nil {
				t.Fatal(err)
			}
			if env.Type == "event" {
				continue
			}
			accepts(t, schema, out)
			if env.OK == strict {
				t.Fatalf("connect strict=%t response=%s", strict, out)
			}
			if strict {
				if env.Error == nil || !strings.Contains(env.Error.Message, "invalid connect params") {
					t.Fatalf("unexpected rejection %s", out)
				}
			} else {
				accepts(t, loadSchema(t, "HelloOK"), env.Payload)
			}
			break
		}
		conn.CloseNow()
	}
}

func TestWorktreeReviewContract(t *testing.T) {
	request := loadSchema(t, "Request")
	accepts(t, request, json.RawMessage(`{"type":"req","id":"1","method":"worktrees.status","params":{"id":"wt_fixture"}}`))
	accepts(t, request, json.RawMessage(`{"type":"req","id":"1","method":"worktrees.diff","params":{"id":"wt_fixture","base":"HEAD","paths":["main.go"],"cursor":"YQ"}}`))
	for _, method := range []string{methods.MethodWorktreesStatus, methods.MethodWorktreesDiff} {
		var frame any
		if err := json.Unmarshal([]byte(`{"type":"req","id":"1","method":"`+method+`","params":{"id":"fixture","directory":"/outside"}}`), &frame); err != nil {
			t.Fatal(err)
		}
		if err := request.Validate(frame); err == nil {
			t.Fatalf("%s accepted a directory", method)
		}
	}
	if _, err := methods.DecodeWorktreesDiffParams(json.RawMessage(`{"id":"fixture","directory":"/outside"}`)); err == nil {
		t.Fatal("daemon accepted a directory")
	}
	if _, err := methods.DecodeWorktreesStatusParams(json.RawMessage(`{"id":"fixture","directory":"/outside"}`)); err == nil {
		t.Fatal("daemon accepted a directory")
	}
	accepts(t, loadSchema(t, "WorktreesStatusResult"), json.RawMessage(`{"branch":"feature","upstream":"main","ahead":1,"behind":2,"files":[{"path":"main.go","index":"M","worktree":"."}]}`))
	accepts(t, loadSchema(t, "WorktreesDiffResult"), json.RawMessage(`{"base":"commit","files":[{"path":"image.png","binary":true,"truncated":false}],"truncated":false}`))
}

func TestGatewaySchemaStrictRequests(t *testing.T) {
	for _, row := range []struct {
		def, raw string
		decode   func() error
	}{
		{"Request", `{"type":"req","id":"1","method":"test","future":true}`, func() error {
			_, err := protocol.ParseGatewayFrame([]byte(`{"type":"req","id":"1","method":"test","future":true}`))
			return err
		}},
		{"PairCode", `{"scopes":["operator.read"],"unknown":true}`, func() error {
			_, err := methods.DecodeDevicePairCodeParams(json.RawMessage(`{"scopes":["operator.read"],"unknown":true}`))
			return err
		}},
		{"ApprovalResolve", `{"id":"1","decision":"deny","unknown":true}`, func() error {
			_, err := methods.DecodeExecApprovalResolveParams(json.RawMessage(`{"id":"1","decision":"deny","unknown":true}`))
			return err
		}},
	} {
		t.Run(row.def, func(t *testing.T) {
			var raw any
			if err := json.Unmarshal([]byte(row.raw), &raw); err != nil {
				t.Fatal(err)
			}
			if err := loadSchema(t, row.def).Validate(raw); err == nil {
				t.Fatal("schema accepted forbidden request")
			}
			if err := row.decode(); err == nil {
				t.Fatal("server decoder accepted forbidden request")
			}
		})
	}
	accepts(t, loadSchema(t, "Response"), json.RawMessage(`{"type":"res","id":"1","ok":true,"payload":null,"future":true}`))
}

func TestMemoryChangedPayloadIsClosedAndEmpty(t *testing.T) {
	schema := loadSchema(t, "")
	accepts(t, schema, protocol.EventFrame{Type: "event", Event: ws.EventMemoryChanged, Payload: json.RawMessage(`{}`)})
	for _, raw := range []string{`{"type":"event","event":"memory.changed"}`, `{"type":"event","event":"memory.changed","payload":null}`, `{"type":"event","event":"memory.changed","payload":{"recordId":"private"}}`} {
		var wire any
		if err := json.Unmarshal([]byte(raw), &wire); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(wire); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}
