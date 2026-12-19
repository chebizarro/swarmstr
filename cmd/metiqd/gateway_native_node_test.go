package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/artifacts"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/protocol/contractfixture"
	"metiq/internal/gateway/ws"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

const fixtureNodeToken = "fixture-private-device-token"

type nativeNodeFixture struct {
	ctx               context.Context
	nodeID, url, path string
	signer            catalogDeviceSigner
	operator          *metiqclient.Client
	reg               *nodeInvocationRegistry
	ws                *ws.Runtime
	results           chan string
	progress          chan string
}

func newNativeNodeFixture(t *testing.T, approved bool) nativeNodeFixture {
	t.Helper()
	return reopenNativeNodeFixture(t, approved, t.TempDir())
}

func reopenNativeNodeFixture(t *testing.T, approved bool, path string) nativeNodeFixture {
	t.Helper()
	signer := bootstrapFixtureSigner(0)
	pub, _ := signer.PublicKey(context.Background())
	id := protocol.DeviceIDFromRawPublicKey(pub)
	cfg := minimalOpenCfg()
	opSigner := bootstrapFixtureSigner(8)
	opPublicKey, _ := opSigner.PublicKey(context.Background())
	cfg.Control.Admins = []state.ControlAdmin{{PubKey: protocol.DeviceIDFromRawPublicKey(opPublicKey)}}
	cfg.Extra = map[string]any{"workspace_dir": path, "pairing": map[string]any{
		"node_pending": []map[string]any{{"node_id": id}},
	}}
	if approved {
		cfg.Extra["pairing"].(map[string]any)["node_paired"] = []map[string]any{
			{"node_id": id, "token": fixtureNodeToken, "commands": []string{"fixture.capture"}},
		}
	}

	config := newRuntimeConfigStore(cfg)
	reg, err := openNodeInvocationRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan string, 16)
	progress := make(chan string, 16)
	legacy := func(context.Context, protocol.RequestFrame) (any, *protocol.ErrorShape) {
		return nil, protocol.NewError(protocol.ErrorCodeInvalidRequest, "unexpected legacy request", nil)
	}
	handle := nativeNodeGateway(reg, config, legacy)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	names := gatewayWSMethods(cfg)
	rt, err := ws.Start(ctx, ws.RuntimeOptions{
		Addr: "127.0.0.1:0", Token: "fixture-shared-token", Methods: names,
		Events: ws.AllPushEvents, MethodDescriptors: methods.MethodDescriptors(names),
		RequirePairedNodes: true, ValidateDeviceToken: gatewayDeviceTokenValidator(config), HandleRequest: handle,
		AfterResponse: func(ctx context.Context, req protocol.RequestFrame, ok bool) {
			if ok && req.Method == methods.MethodNodeInvokeProgress {
				var packet methods.NodeInvokeProgressRequest
				_ = json.Unmarshal(req.Params, &packet)
				select {
				case progress <- packet.InvokeID:
				case <-ctx.Done():
				}
			}
			if ok && req.Method == methods.MethodNodeInvokeResult {
				var ref nodeRunRef
				_ = json.Unmarshal(req.Params, &ref)
				select {
				case results <- ref.RunID:
				case <-ctx.Done():
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(ctx) })
	f := nativeNodeFixture{ctx: ctx, nodeID: id, path: path, url: "ws://" + rt.Addr() + "/ws", signer: signer, reg: reg, ws: rt, results: results, progress: progress}
	f.operator, err = f.dial("operator", "fixture-shared-token", opSigner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.operator.Close() })
	return f
}

func (f nativeNodeFixture) dial(role, token string, signer metiqclient.DeviceSigner) (*metiqclient.Client, error) {
	return metiqclient.Dial(f.ctx, metiqclient.Options{
		Endpoint: f.url, Role: role, DeviceSigner: signer, Commands: []string{"fixture.capture"}, Capabilities: []string{"fixture"},
		Client: metiqclient.ClientMetadata{ID: "node-fixture", Version: "test", Platform: "test", Mode: role},
		Credentials: func(context.Context) (metiqclient.Credentials, error) {
			return metiqclient.Credentials{Token: token}, nil
		},
	})
}

func nodeParams(value any) json.RawMessage { raw, _ := json.Marshal(value); return raw }

func (f nativeNodeFixture) invoke(t *testing.T, run string, hold bool) json.RawMessage {
	t.Helper()
	reply, err := f.operator.Call(f.ctx, methods.MethodNodeInvoke, nodeParams(map[string]any{
		"node_id": f.nodeID, "run_id": run, "command": "fixture.capture", "args": map[string]any{"hold": hold},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func (f nativeNodeFixture) result(t *testing.T, run, status string) nodeInvocationRecord {
	t.Helper()
	select {
	case got := <-f.results:
		if got != run {
			t.Fatalf("result %s, want %s", got, run)
		}
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	f.reg.mu.Lock()
	defer f.reg.mu.Unlock()
	rec := f.reg.runs[run]
	if rec.Status != status {
		t.Fatalf("run %s: status %s, want %s (%v)", run, rec.Status, status, rec.Error)
	}
	return rec
}

func (f nativeNodeFixture) verifyArtifact(t *testing.T, rec nodeInvocationRecord) {
	t.Helper()
	if rec.artifact == nil {
		t.Fatal("missing invocation artifact")
	}
	store := artifacts.NewStore(filepath.Join(f.path, ".metiq", "artifacts"))
	query := artifacts.Query{RunID: rec.RunID, AgentID: f.nodeID}
	_, data, err := store.Download(rec.artifact.ArtifactID, query)
	sum := sha256.Sum256(data)
	if err != nil || string(data) != "fixture\x00capture" || rec.artifact.Size != len(data) ||
		rec.artifact.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("unexpected artifact bytes/receipt: %v", err)
	}
	query.RunID = "another-run"
	if _, _, err := store.Download(rec.artifact.ArtifactID, query); !errors.Is(err, artifacts.ErrNotFound) {
		t.Fatalf("artifact visible under another invocation: %v", err)
	}
}

func TestNodeRejectsPendingPairing(t *testing.T) {
	f := newNativeNodeFixture(t, false)
	node, err := f.dial("node", "fixture-shared-token", f.signer)
	if node != nil {
		node.Close()
		t.Fatal("shared token admitted pending node")
	}
	var rejection *metiqclient.GatewayError
	if !errors.As(err, &rejection) || !strings.Contains(string(rejection.Details), "DEVICE_AUTH_NOT_PAIRED") {
		t.Fatalf("expected pairing rejection, got %v", err)
	}
	if _, err := f.operator.Call(f.ctx, methods.MethodNodeInvoke, nodeParams(map[string]any{
		"node_id": f.nodeID, "command": "fixture.capture",
	})); err == nil {
		t.Fatal("pending invocation accepted")
	}
}

func TestNativeNodeInvocationRestart(t *testing.T) {
	stateDir := t.TempDir()
	invoke := func(t *testing.T, f nativeNodeFixture, run string) json.RawMessage {
		t.Helper()
		if run != "interrupted" {
			return f.invoke(t, run, false)
		}
		response, err := f.operator.Call(f.ctx, methods.MethodNodeInvoke, nodeParams(map[string]any{
			"node_id": f.nodeID, "run_id": run, "command": "fixture.capture",
		}))
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	run := func(t *testing.T) {
		f := reopenNativeNodeFixture(t, true, stateDir)
		node, err := f.dial("node", fixtureNodeToken, f.signer)
		if err != nil {
			t.Fatal(err)
		}
		defer node.Close()
		sub, err := node.Subscribe(f.ctx, metiqclient.SubscriptionSpec{Events: []string{ws.EventNodeInvokeRequest, ws.EventNodeInvokeCancel}, BufferSize: 8})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"done", "interrupted"} {
			invoke(t, f, id)
			select {
			case event := <-sub.Events:
				var ref nodeRunRef
				if err := json.Unmarshal(event.Payload, &ref); err != nil || ref.RunID != id {
					t.Fatalf("unexpected event: %s", event.Payload)
				}
			case <-f.ctx.Done():
				t.Fatal(f.ctx.Err())
			}
			if id == "done" {
				if _, err := node.Call(f.ctx, methods.MethodNodeInvokeResult, nodeParams(map[string]any{
					"node_id": f.nodeID, "run_id": id, "status": "ok", "result": map[string]any{"artifact_id": "saved"},
				})); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if !t.Run("before", run) {
		return
	}
	t.Run("after", func(t *testing.T) {
		f := reopenNativeNodeFixture(t, true, stateDir)
		// With no node connected, these calls can only be served from the ledger.
		for _, tc := range []struct{ id, field, value string }{
			{"done", "status", `"ok"`}, {"done", "result", `{"artifact_id":"saved"}`},
			{"interrupted", "status", `"error"`},
		} {
			var receipt map[string]json.RawMessage
			if err := json.Unmarshal(invoke(t, f, tc.id), &receipt); err != nil || string(receipt[tc.field]) != tc.value {
				t.Fatalf("%s: %s = %s, want %s (%v)", tc.id, tc.field, receipt[tc.field], tc.value, err)
			}
		}
		if _, err := f.operator.Call(f.ctx, methods.MethodNodeInvoke, nodeParams(map[string]any{
			"node_id": f.nodeID, "run_id": "done", "command": "fixture.capture", "args": map[string]any{"hold": true},
		})); err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("mismatched replay: %v", err)
		}
		node, err := f.dial("node", fixtureNodeToken, f.signer)
		if err != nil {
			t.Fatal(err)
		}
		defer node.Close()
		sub, err := node.Subscribe(f.ctx, metiqclient.SubscriptionSpec{Events: []string{ws.EventNodeInvokeRequest, ws.EventNodeInvokeCancel}, BufferSize: 8})
		if err != nil {
			t.Fatal(err)
		}
		f.invoke(t, "done", false)
		invoke(t, f, "interrupted")
		f.invoke(t, "fresh", false)
		select {
		case event := <-sub.Events:
			var ref nodeRunRef
			if err := json.Unmarshal(event.Payload, &ref); err != nil || ref.RunID != "fresh" {
				t.Fatalf("replay was dispatched: %s", event.Payload)
			}
		case <-f.ctx.Done():
			t.Fatal(f.ctx.Err())
		}
	})
}

func TestNodeDuplicateInvokeDoesNotCaptureTwice(t *testing.T) {
	f := newNativeNodeFixture(t, true)
	node, err := f.dial("node", fixtureNodeToken, f.signer)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	if _, err := node.Call(f.ctx, ws.MethodEventsSubscribe, nodeParams(map[string]any{"events": []string{ws.EventNodeInvokeProgress}})); err == nil {
		t.Fatal("node subscribed to operator progress")
	}
	sub, err := node.Subscribe(f.ctx, metiqclient.SubscriptionSpec{Events: []string{ws.EventNodeInvokeRequest, ws.EventNodeInvokeCancel}, BufferSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	unlisted, err := f.dial("operator", "fixture-shared-token", bootstrapFixtureSigner(9))
	if err != nil {
		t.Fatal(err)
	}
	defer unlisted.Close()
	if _, err := unlisted.Call(f.ctx, methods.MethodNodeInvoke, nodeParams(map[string]any{
		"node_id": f.nodeID, "command": "fixture.capture",
	})); err == nil || !strings.Contains(err.Error(), "not an admin") {
		t.Fatalf("control ACL bypass: %v", err)
	}
	first := f.invoke(t, "first", false)
	if repeat := f.invoke(t, "first", false); string(first) != string(repeat) {
		t.Fatalf("replayed invoke changed receipt: %s", repeat)
	}
	next := func(name, run string) {
		t.Helper()
		select {
		case event := <-sub.Events:
			var ref nodeRunRef
			if event.Name != name || json.Unmarshal(event.Payload, &ref) != nil || ref.NodeID != f.nodeID || ref.RunID != run {
				t.Fatalf("unexpected node event: %s %s", event.Name, event.Payload)
			}
		case <-f.ctx.Done():
			t.Fatal(f.ctx.Err())
		}
	}
	next(ws.EventNodeInvokeRequest, "first")
	const data = "fixture\x00capture"
	sum := sha256.Sum256([]byte(data))
	header := nodeArtifactRequest{nodeRunRef{f.nodeID, "first"}, "bad", "application/octet-stream"}
	if _, err := node.UploadNodeArtifact(f.ctx, nodeParams(header), []byte(data)); err == nil {
		t.Fatal("bad hash accepted")
	}
	header.SHA256 = hex.EncodeToString(sum[:])
	if _, err := node.UploadNodeArtifact(f.ctx, nodeParams(header), bytes.Repeat([]byte{0}, protocol.NodeArtifactMaxBytes+1)); err == nil {
		t.Fatal("oversized artifact accepted")
	}
	if _, err := f.operator.UploadNodeArtifact(f.ctx, nodeParams(header), []byte(data)); err == nil {
		t.Fatal("operator upload accepted")
	}
	header.NodeID = "another-node"
	if _, err := node.UploadNodeArtifact(f.ctx, nodeParams(header), []byte(data)); err == nil {
		t.Fatal("spoofed node accepted")
	}
	header.NodeID = f.nodeID
	for i := 0; i < 2; i++ {
		if _, err := node.UploadNodeArtifact(f.ctx, nodeParams(header), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := node.Call(f.ctx, methods.MethodNodeInvokeResult, nodeParams(map[string]any{
		"node_id": f.nodeID, "run_id": "first", "status": "ok",
	})); err != nil {
		t.Fatal(err)
	}
	f.verifyArtifact(t, f.result(t, "first", "ok"))
	f.invoke(t, "second", true)
	next(ws.EventNodeInvokeRequest, "second") // ordering fence: no duplicate 'first'
	ref := nodeRunRef{f.nodeID, "second"}
	if _, err := node.Call(f.ctx, methods.MethodNodeInvokeCancel, nodeParams(ref)); err == nil {
		t.Fatal("node cancel accepted")
	}
	if _, err := f.operator.Call(f.ctx, methods.MethodNodeInvokeCancel, nodeParams(ref)); err != nil {
		t.Fatal(err)
	}
	next(ws.EventNodeInvokeCancel, "second")
	if _, err := node.Call(f.ctx, methods.MethodNodeInvokeResult, nodeParams(map[string]any{
		"node_id": f.nodeID, "run_id": "second", "status": "cancelled", "error": "cancelled",
	})); err != nil {
		t.Fatal(err)
	}
	f.result(t, "second", "cancelled")
}

func TestNativeNodeRunners(t *testing.T) {
	if os.Getenv("METIQ_CONFORMANCE_NATIVE") == "" && os.Getenv("METIQ_CONFORMANCE_SWIFT") == "" {
		t.Skip("native executables are supplied by client-conformance.sh")
	}
	for _, runner := range []string{"c", "swift"} {
		if os.Getenv(map[string]string{"c": "METIQ_CONFORMANCE_NATIVE", "swift": "METIQ_CONFORMANCE_SWIFT"}[runner]) == "" {
			continue
		}
		t.Run(runner+"/TestNodeRejectsPendingPairing", func(t *testing.T) {
			f := newNativeNodeFixture(t, false)
			_, reason := f.startRunner(t, runner, "fixture-shared-token")
			if reason != "DEVICE_AUTH_NOT_PAIRED" {
				t.Fatalf("pending node response: %q", reason)
			}
		})
		t.Run(runner+"/TestNodeDuplicateInvokeDoesNotCaptureTwice", func(t *testing.T) {
			f := newNativeNodeFixture(t, true)
			quit, reason := f.startRunner(t, runner, fixtureNodeToken)
			if reason != "" {
				t.Fatalf("node denied: %s", reason)
			}
			f.invoke(t, "first", false)
			f.invoke(t, "first", false)
			first := f.result(t, "first", "ok")
			f.verifyArtifact(t, first)
			// Deliberately inject a replay after completion to check native
			// dedupe independently of the real daemon's duplicate suppression.
			if !f.ws.EmitToConnection(first.nativeConnection, ws.EventNodeInvokeRequest, map[string]any{
				"node_id": f.nodeID, "run_id": "first", "command": "fixture.capture",
				"args": map[string]any{"hold": false}, "deadline_ms": time.Now().Add(time.Minute).UnixMilli(),
			}) {
				t.Fatal("could not inject native replay")
			}
			f.invoke(t, "second", false)
			second := f.result(t, "second", "ok")
			f.verifyArtifact(t, second)
			if first.artifact.ArtifactID == second.artifact.ArtifactID {
				t.Fatal("identical bytes rebound invocation metadata")
			}
			if got := quit(); got != "2" {
				t.Fatalf("adapter executed %s times, want 2", got)
			}
		})
		t.Run(runner+"/TestNodeReportsCancellation", func(t *testing.T) {
			f := newNativeNodeFixture(t, true)
			quit, reason := f.startRunner(t, runner, fixtureNodeToken)
			if reason != "" {
				t.Fatalf("node denied: %s", reason)
			}
			f.invoke(t, "held", true)
			select {
			case got := <-f.progress:
				if got != "held" {
					t.Fatalf("unexpected progress: %s", got)
				}
			case <-f.ctx.Done():
				t.Fatal(f.ctx.Err())
			}
			if _, err := f.operator.Call(f.ctx, methods.MethodNodeInvokeCancel, nodeParams(nodeRunRef{f.nodeID, "held"})); err != nil {
				t.Fatal(err)
			}
			if rec := f.result(t, "held", "cancelled"); rec.artifact != nil || rec.Error != "cancelled" || rec.Result != nil {
				t.Fatal("cancelled run retained a result")
			}
			quit()
		})
	}
}

func (f nativeNodeFixture) startRunner(t *testing.T, runner, token string) (quit func() string, denial string) {
	t.Helper()
	if runner == "c" {
		n := contractfixture.StartNative(t, f.ctx, strings.Repeat("00", ed25519.SeedSize))
		reply := n.Do("nodeStart", map[string]any{"endpoint": f.url, "node_id": f.nodeID, "token": token})
		return func() string { return string(n.Require("nodeQuit", nil)) }, reply.Error
	}
	cmd := exec.CommandContext(f.ctx, os.Getenv("METIQ_CONFORMANCE_SWIFT"), "node-test", f.url, token)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	reader := bufio.NewReader(stdout)
	line := func() string {
		s, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("swift node fixture: %v", err)
		}
		return strings.TrimSpace(s)
	}
	ready := line()
	if ready != "ready" {
		return nil, strings.TrimPrefix(ready, "denied ")
	}
	return func() string {
		if _, err := io.WriteString(in, "quit\n"); err != nil {
			t.Fatal(fmt.Errorf("swift quit: %w", err))
		}
		return line()
	}, ""
}
