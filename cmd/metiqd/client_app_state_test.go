package main

import (
	"path/filepath"
	"testing"

	"metiq/internal/gateway/methods"
)

func TestQuitDuringCaptureRecordsCancelledResult(t *testing.T) {
	reg := newNodeInvocationRegistry()
	run := reg.Begin(methods.NodeInvokeRequest{NodeID: "node", Command: "screen.capture"})
	req, err := methods.DecodeNodeResultParams([]byte(`{"node_id":"node","run_id":"capture-run","status":"cancelled","error":"cancelled"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.RunID = run.RunID
	got, err := withActiveNode(reg, req.NodeID, func() (map[string]any, error) { return applyNodeResult(reg, req) })
	if err != nil || got["ok"] != true || got["status"] != "cancelled" || got["error"] != "cancelled" ||
		got["node_id"] != run.NodeID || got["run_id"] != run.RunID || got["result"] != nil {
		t.Fatalf("cancelled result = %v, err = %v", got, err)
	}
	// Once the result has been recorded, late progress must not reopen the capture.
	progress, err := reg.AddProgress(methods.NodeInvokeProgressRequest{InvokeID: run.RunID, NodeID: run.NodeID, Seq: 0, Chunk: "late"})
	if err != nil || progress.Accepted || progress.Record.Status != "cancelled" {
		t.Fatalf("cancelled run accepted late progress: %+v, %v", progress, err)
	}
}

func TestPendingApprovalReopensFromDaemonStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.json")
	reg, err := newExecApprovalsRegistryAt(path)
	if err != nil {
		t.Fatal(err)
	}
	requested, err := reg.RequestDurable(methods.ExecApprovalRequestRequest{
		Command: "/bin/echo fixture", TimeoutMS: 60_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := newExecApprovalsRegistryAt(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := applyExecApprovalList(fresh, methods.ExecApprovalListRequest{})
	if err != nil || len(got) != 1 || got[0]["id"] != requested.ID || got[0]["status"] != "pending" {
		t.Fatalf("pending approval did not reload: %v, %v", got, err)
	}
}
