package transcripts

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"metiq/internal/gateway/methods"
)

func TestDirectoryArchive(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("first.json", `{"meetingId":"weekly","accountId":"ops","startedAt":"2026-12-17T13:00:00+01:00","text":"Old meeting"}`)
	const second = `{"meetingId":"weekly","title":"Standup","accountId":"ops","agentId":"bot","startedAt":"2026-12-18T12:00:00Z","text":"Ada: Hello\r\n\nLin: Shipping","summary":{"overview":"Release notes","markdown":"## Release notes","utteranceCount":2}}`
	write("second.json", second)
	open := func() *Archive {
		t.Helper()
		a, err := Open(t.Context(), state, DirectoryProvider{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := open()
	_ = open() // same files are idempotent
	for _, name := range []string{"first.json", "second.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	a = open() // archive survives restart with an empty import directory
	call := func(method, raw string) map[string]any {
		t.Helper()
		result, shape := a.Call(method, json.RawMessage(raw))
		if shape != nil {
			t.Fatalf("%s: %+v", method, shape)
		}
		return result.(map[string]any)
	}
	list := call(methods.MethodTranscriptsList, `{"accountId":"ops","limit":1}`)
	s := list["sessions"].([]session)[0]
	if s.Title != "Standup" || !s.HasSummary || s.Count != 2 || s.Selector != "manual-transcript/weekly/2026-12-18T12:00:00Z" {
		t.Fatalf("unexpected meeting: %+v", s)
	}
	cur := *list["nextCursor"].(*string)
	if next := call(methods.MethodTranscriptsList, `{"accountId":"ops","limit":1,"cursor":"`+cur+`"}`)["sessions"].([]session); len(next) != 1 || next[0].Started.Day() != 17 {
		t.Fatalf("next page: %+v", next)
	}
	if got := call(methods.MethodTranscriptsList, `{"providerId":"manual-transcript","agentId":"bot","query":"release","startedAfter":"2026-12-18T12:00:00Z","startedBefore":"2026-12-19T12:00:00Z"}`)["sessions"].([]session); len(got) != 1 {
		t.Fatalf("filtered list: %+v", got)
	}
	if _, shape := a.Call(methods.MethodTranscriptsList, json.RawMessage(`{"cursor":"`+cur+`"}`)); shape == nil {
		t.Fatal("cursor accepted with different filter")
	}
	prefix := `{"selector":"` + s.Selector + `"`
	if _, ok := call(methods.MethodTranscriptsGet, prefix+`}`)["utterances"]; ok {
		t.Fatal("unsolicited utterances")
	}
	got := call(methods.MethodTranscriptsGet, prefix+`,"includeUtterances":true,"limit":1}`)
	if got["utterances"].([]Utterance)[0].Speaker != "Ada" || got["summary"].(*Summary).Overview != "Release notes" {
		t.Fatalf("get: %+v", got)
	}
	cur = *got["nextCursor"].(*string)
	got = call(methods.MethodTranscriptsGet, prefix+`,"includeUtterances":true,"cursor":"`+cur+`"}`)
	if got["utterances"].([]Utterance)[0].Text != "Shipping" || got["nextCursor"] != nil {
		t.Fatalf("get page 2: %+v", got)
	}
	for _, format := range []string{"markdown", "jsonl"} {
		export := call(methods.MethodTranscriptsExport, prefix+`,"format":"`+format+`"}`)
		data, err := base64.StdEncoding.DecodeString(export["data"].(string))
		if err != nil || export["sizeBytes"] != len(data) || !strings.Contains(string(data), "Shipping") {
			t.Fatalf("export: %q %v", data, err)
		}
	}
	if got := call(methods.MethodTranscriptsStatus, `{}`)["latestTranscript"].(*session); got.Selector != s.Selector {
		t.Fatalf("status latest: %+v", got)
	}
	for _, params := range []string{`{"selector":"../../missing"}`, `{"selector":null}`, `{"selector":"` + s.Selector + `","limit":101}`} {
		if _, shape := a.Call(methods.MethodTranscriptsGet, json.RawMessage(params)); shape == nil {
			t.Fatalf("accepted %s", params)
		}
	}
	write("conflict.json", strings.Replace(second, "Shipping", "Changed", 1))
	if _, err := Open(t.Context(), state, DirectoryProvider{Dir: dir}); err == nil || !strings.Contains(err.Error(), "conflicting snapshot") {
		t.Fatalf("reimport conflict: %v", err)
	}
}
