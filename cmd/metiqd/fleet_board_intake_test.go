package main

import (
	"errors"
	"strings"
	"testing"

	"metiq/internal/agent"
	"metiq/internal/store/state"
)

func TestBoardTurnResult(t *testing.T) {
	merge := strings.Repeat("ab", 20)
	for _, c := range []struct {
		text            string
		err             error
		outcome, commit string
	}{
		{`{"report":"evidence","merge_commit":"` + merge + `"}`, nil, "reported", merge},
		{`{"report":"foreman needed","escalate":true,"merge_commit":"` + merge + `"}`, nil, "escalated", ""},
		{"unstructured report", nil, "escalated", ""},
		{"", nil, "no-reply", ""},
		{"private provider error", errors.New("failure"), "failed", ""},
	} {
		result := boardTurnResult(agent.TurnResult{Text: c.text}, c.err, []state.UsageAttempt{{Model: "test/model"}})
		if result.Outcome != c.outcome || result.MergeCommit != c.commit || result.Model != "test/model" || strings.Contains(result.Reply, "private provider error") {
			t.Errorf("unexpected result: %+v", result)
		}
	}
}
