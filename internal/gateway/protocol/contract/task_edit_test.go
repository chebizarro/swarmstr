package contract_test

import (
	"encoding/json"
	"slices"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/store/state"
)

func TestTaskEditContract(t *testing.T) {
	frame := loadSchema(t, "")
	for method, scope := range map[string]string{methods.MethodTasksUpdate: protocol.MethodScopeOperatorWrite, methods.MethodPlansGet: protocol.MethodScopeOperatorRead} {
		d := methods.MethodDescriptor(method)
		if d.Scope != scope || d.ControlPlaneWrite || methods.ControlMethodReplayPolicy(method) != methods.ControlReplayNone || !slices.Contains(methods.SupportedMethods(), method) {
			t.Fatalf("descriptor or replay policy: %+v", d)
		}
	}
	for _, tc := range []struct {
		method, params string
		valid          bool
	}{
		{"tasks.update", `{"task_id":"a","expected_revision":1,"changes":{"dependencies":[],"title":"new"}}`, true},
		{"tasks.update", `{"task_id":"a","expected_revision":0,"changes":{"title":"new"}}`, false},
		{"tasks.update", `{"task_id":"a","changes":{"title":"new"}}`, false},
		{"tasks.update", `{"task_id":"a","expected_revision":1,"changes":{"run_id":"x"}}`, false},
		{"tasks.update", `{"task_id":"a","expected_revision":1,"changes":{"title":null}}`, false},
		{"tasks.update", `{"task_id":"a","expected_revision":1,"changes":{"TITLE":"x"}}`, false},
		{"tasks.update", `{"task_id":"a","expected_revision":1,"changes":{}}`, false},
		{"plans.get", `{"plan_id":"p"}`, true},
		{"plans.get", `{"plan_id":" "}`, false},
		{"plans.get", `{"plan_id":"p","approve":true}`, false},
	} {
		var params any
		if err := json.Unmarshal([]byte(tc.params), &params); err != nil {
			t.Fatal(err)
		}
		schemaErr := frame.Validate(map[string]any{"type": "req", "id": "test", "method": tc.method, "params": params})
		var decodeErr error
		if tc.method == "tasks.update" {
			_, decodeErr = methods.DecodeTasksUpdateParams(json.RawMessage(tc.params))
		} else {
			_, decodeErr = methods.DecodePlansGetParams(json.RawMessage(tc.params))
		}
		if (schemaErr == nil) != tc.valid || (decodeErr == nil) != tc.valid {
			t.Errorf("%s schema=%v decoder=%v", tc.params, schemaErr, decodeErr)
		}
	}
	if _, err := methods.DecodeTasksUpdateParams(json.RawMessage(`{"task_id":"a","expected_revision":1,"changes":{"title":"x","title":"y"}}`)); err == nil {
		t.Fatal("duplicate patch key accepted")
	}
	accepts(t, loadSchema(t, "TasksUpdateResult"), methods.TasksGetResponse{Task: state.TaskSpec{TaskID: "a", Title: "new", Status: state.TaskStatusReady, Revision: 2}})
	accepts(t, loadSchema(t, "PlansGetResult"), state.PlanProjection{Plan: state.PlanSpec{PlanID: "p", Status: state.PlanStatusActive, Revision: 1}, Approvals: []state.PlanApproval{{PlanID: "p", Revision: 1, Decision: state.PlanApprovalApproved, Actor: "operator", CreatedAt: 1}}})
}
