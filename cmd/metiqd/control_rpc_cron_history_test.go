package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestCronRetainedHistoryAndFailureAcknowledgement(t *testing.T) {
	capture := desktopCaptureAt(t, os.Getenv("METIQ_DESKTOP_CRON_CAPTURE"), strings.NewReplacer())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = gatewayws.ContextWithControlPrincipal(ctx, gatewayws.ControlPrincipal{Authenticated: true, Role: "operator", PubKey: "profile", Scopes: []string{protocol.MethodScopeOperatorAdmin}})
	store := newTestStore()
	repo := state.NewDocsRepository(store, "cron-test")
	transcripts := state.NewTranscriptRepository(store, "cron-test")
	reg := newCronRegistry()
	job := reg.Add(methods.CronAddRequest{ID: "job", Method: methods.MethodAgent, Params: json.RawMessage(`{"session_id":"common","message":"exact input"}`)})
	if err := reg.Save(ctx, repo); err != nil {
		t.Fatal(err)
	}
	jobs := newAgentJobRegistry()
	run, err := executeRetainedCronRun(ctx, ctx, reg, repo, transcripts, jobs, job, func(context.Context, string, json.RawMessage) (any, error) {
		jobs.Begin("agent-execution", "common")
		// The registry publishes completion, even when it precedes the waiter.
		jobs.Finish("agent-execution", "exact output", nil)
		return map[string]any{"run_id": "agent-execution"}, nil
	})
	if err != nil || run.TranscriptID == "" {
		t.Fatalf("run: %+v %v", run, err)
	}
	if _, err := transcripts.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "common", EntryID: "unrelated", Role: "user", Text: "must not leak"}); err != nil {
		t.Fatal(err)
	}
	failed, err := executeRetainedCronRun(ctx, ctx, reg, repo, transcripts, jobs, job, func(context.Context, string, json.RawMessage) (any, error) { return nil, errors.New("failed") })
	if err == nil || failed.Status != "error" {
		t.Fatalf("failure: %+v %v", failed, err)
	}
	reg = newCronRegistry()
	if err := reg.Load(ctx, repo); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "profiles.json")
	profiles, err := userprofiles.NewManagerAt(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profiles.EnsureForIdentity("profile"); err != nil {
		t.Fatal(err)
	}
	h := newControlRPCHandler(controlRPCDeps{cronJobs: reg, docsRepo: repo, transcriptRepo: transcripts, userProfiles: profiles})
	call := func(method string, params map[string]any) (map[string]any, error) {
		raw, _ := json.Marshal(params)
		out, err := h.handleCronHistory(ctx, nostruntime.ControlRPCInbound{Params: raw}, method)
		if err != nil {
			return nil, err
		}
		if capture != nil && method == methods.MethodCronHistory {
			capture.record(method, raw, setupParams(t, out.Result), nil)
		}
		return out.Result.(map[string]any), nil
	}
	params := map[string]any{"id": job.ID, "runId": run.RunID, "limit": 1}
	page, err := call(methods.MethodCronHistory, params)
	if err != nil || page["nextCursor"] == nil || page["messages"].([]map[string]any)[0]["content"] != "exact input" {
		t.Fatalf("first page: %v %v", page, err)
	}
	params["cursor"] = page["nextCursor"]
	page, err = call(methods.MethodCronHistory, params)
	if err != nil || page["nextCursor"] != nil || page["messages"].([]map[string]any)[0]["content"] != "exact output" {
		t.Fatalf("second page: %v %v", page, err)
	}
	params["runId"] = failed.RunID
	if _, err := call(methods.MethodCronHistory, params); err == nil {
		t.Fatal("cross-run cursor accepted")
	}
	out, err := call(methods.MethodCronAcknowledgeFailure, map[string]any{"id": job.ID, "failedAtMs": failed.Started - 1})
	if err != nil || out["acknowledgedAtMs"] != nil {
		t.Fatalf("stale ack: %v %v", out, err)
	}
	out, err = call(methods.MethodCronAcknowledgeFailure, map[string]any{"id": job.ID, "failedAtMs": failed.Started})
	if err != nil || out["acknowledgedAtMs"] != failed.Started {
		t.Fatalf("ack: %v %v", out, err)
	}
	reloaded, err := userprofiles.NewManagerAt(path)
	if err != nil {
		t.Fatal(err)
	}
	prefs, err := reloaded.Preferences("profile", []string{userprofiles.CronFailureDismissalsKey})
	if err != nil || prefs[userprofiles.CronFailureDismissalsKey].(map[string]any)[job.ID] != float64(failed.Started) {
		t.Fatalf("durable preferences: %v %v", prefs, err)
	}
}
