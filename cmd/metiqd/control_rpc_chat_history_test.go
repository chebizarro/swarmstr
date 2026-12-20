package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"metiq/internal/autoreply"
	"metiq/internal/gateway/methods"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

func TestChatHistoryDeltaCursor(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	docs := state.NewDocsRepository(store, "daemon")
	transcript := state.NewTranscriptRepository(store, "daemon")
	for _, key := range []string{"session", "other"} {
		if _, err := docs.PutSession(ctx, key, state.SessionDoc{SessionID: key}); err != nil {
			t.Fatal(err)
		}
	}
	appendEntry := func(id, role string, unix int64) {
		t.Helper()
		if _, err := transcript.PutEntry(ctx, state.TranscriptEntryDoc{SessionID: "session", EntryID: id, Role: role, Text: id + role, Unix: unix, Meta: map[string]any{"tool_call_id": "tool-1"}}); err != nil {
			t.Fatal(err)
		}
	}
	runs := newChatAbortRegistry()
	end := runs.trackProjectedChatRun("session", "run", "main")
	defer end()
	mailboxes := autoreply.NewSteeringMailboxRegistry(8, autoreply.QueueDropNewest)
	for _, owner := range []string{"caller", "someone-else"} {
		mailboxes.Get("session").Enqueue(autoreply.SteeringMessage{EventID: owner, SenderID: owner, Source: "gateway", Text: owner})
	}
	h := controlRPCHandler{deps: controlRPCDeps{docsRepo: docs, transcriptRepo: transcript, chatCancels: runs, steeringMailboxes: mailboxes, configState: newRuntimeConfigStore(minimalOpenCfg())}}
	fetch := func(key, cursor string, known any) map[string]any {
		t.Helper()
		params, err := json.Marshal(map[string]any{"sessionKey": key, "cursor": cursor, "knownState": known})
		if err != nil {
			t.Fatal(err)
		}
		result, err := h.Handle(ctx, nostruntime.ControlRPCInbound{Method: methods.MethodChatHistory, Params: params, FromPubKey: "caller", Internal: true})
		if err != nil {
			t.Fatal(err)
		}
		return result.Result.(map[string]any)
	}
	appendEntry("one", "user", 1)
	full := fetch("session", "", nil)
	if full["kind"] != "full" || full["inFlightRun"].(*projectedChatRun).RunID != "run" {
		t.Fatalf("full = %#v", full)
	}
	pending := full["pendingInputs"].(map[string]any)["items"].([]autoreply.PendingSteeringInput)
	if len(pending) != 1 || pending[0].ID != "caller" {
		t.Fatalf("pending = %#v", pending)
	}
	appendEntry("two", "tool", 2)
	delta := fetch("session", full["deltaCursor"].(string), full["stateRevision"])
	if messages := delta["messages"].([]state.TranscriptEntryDoc); delta["kind"] != "delta" || len(messages) != 1 || messages[0].EntryID != "two" {
		t.Fatalf("delta = %#v", delta)
	}
	if _, present := delta["pendingInputs"]; present {
		t.Fatal("unchanged pending state was retransmitted")
	}
	if activity := delta["activity"].([]map[string]any); len(activity) != 1 {
		t.Fatalf("activity = %#v", activity)
	}
	end()
	next := fetch("session", delta["deltaCursor"].(string), delta["stateRevision"])
	if run, present := next["inFlightRun"]; !present || run.(*projectedChatRun) != nil {
		t.Fatalf("completed run was not cleared: %#v", next)
	}
	if got := fetch("other", delta["deltaCursor"].(string), nil); got["kind"] != "full" {
		t.Fatalf("accepted another session's cursor: %#v", got)
	}
	appendEntry("one", "assistant", 1)
	if got := fetch("session", delta["deltaCursor"].(string), nil); got["kind"] != "full" {
		t.Fatalf("accepted stale cursor after edit: %#v", got)
	}
}

func TestChatHistoryBackwardPages(t *testing.T) {
	entries := []state.TranscriptEntryDoc{
		{EntryID: "a"}, {EntryID: "b"}, {EntryID: "c"}, {EntryID: "d"}, {EntryID: "e"},
	}
	fetch := func(raw string, entries []state.TranscriptEntryDoc) (map[string]any, error) {
		t.Helper()
		req, err := methods.DecodeChatHistoryParams(json.RawMessage(raw))
		if err != nil {
			return nil, err
		}
		req, err = req.Normalize()
		if err != nil {
			return nil, err
		}
		return projectChatHistory(req, entries, nil, nil)
	}
	check := func(raw string, entries []state.TranscriptEntryDoc, want ...string) string {
		t.Helper()
		res, err := fetch(raw, entries)
		if err != nil {
			t.Fatal(err)
		}
		msgs := res["messages"].([]state.TranscriptEntryDoc)
		if res["kind"] != "full" || len(msgs) != len(want) {
			t.Fatalf("unexpected page: %v", res)
		}
		for i, id := range want {
			if msgs[i].EntryID != id {
				t.Fatalf("messages[%d] = %q, want %q", i, msgs[i].EntryID, id)
			}
		}
		older, _ := res["olderCursor"].(string)
		return older
	}
	params := func(session, cursor string) string {
		return fmt.Sprintf(`{"sessionKey":%q,"limit":2,"beforeCursor":%q}`, session, cursor)
	}
	cursor := check(`{"sessionKey":"s","limit":2,"cursor":"invalid"}`, entries, "d", "e")
	// An append must not shift either page boundary.
	entries = append(entries, state.TranscriptEntryDoc{EntryID: "f"})
	older := check(params("s", cursor), entries, "b", "c")
	if next := check(params("s", older), entries, "a"); next != "" {
		t.Fatalf("unexpected cursor after oldest entry: %q", next)
	}
	if _, err := fetch(params("different", cursor), entries); err == nil {
		t.Fatal("accepted cursor for a different session")
	}
	entries[3].Text = "edited boundary"
	if _, err := fetch(params("s", cursor), entries); err == nil {
		t.Fatal("accepted cursor after boundary was edited")
	}
	if _, err := fetch(fmt.Sprintf(`{"sessionKey":"s","cursor":"delta","beforeCursor":%q}`, older), entries); err == nil {
		t.Fatal("accepted both cursor types")
	}
}
