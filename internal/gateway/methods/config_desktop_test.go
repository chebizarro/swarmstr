package methods

import (
	"encoding/json"
	"strings"
	"testing"

	"metiq/internal/store/state"
)

func TestTalkSettingsProjectOnlyVerifiedLeaves(t *testing.T) {
	cfg := state.ConfigDoc{Extra: map[string]any{"talk": map[string]any{
		"apiKey": "secret-canary", "tts_provider": "openai", "voice_model": "alloy",
		"stt_provider": "not-consumed",
	}}}
	changes := []ConfigDesktopChange{
		{Path: "talk.tts_provider", Value: json.RawMessage(`"elevenlabs"`)},
		{Path: "talk.voice_model", Value: json.RawMessage(`"Rachel"`)},
		{Path: "talk.barge_in_sensitivity", Value: json.RawMessage(`0.8`)},
	}
	next, err := ApplyDesktopConfigChanges(cfg, changes)
	if err != nil {
		t.Fatal(err)
	}
	values := ProjectDesktopConfig(next).Values
	if values["talk.tts_provider"] != "elevenlabs" || values["talk.voice_model"] != "Rachel" ||
		values["talk.barge_in_sensitivity"] != 0.8 {
		t.Fatalf("unexpected Talk values: %v", values)
	}
	encoded, err := json.Marshal(values)
	if err != nil || strings.Contains(string(encoded), "secret-canary") || strings.Contains(string(encoded), "stt_provider") {
		t.Fatal("Talk projection included an unqualified field")
	}
	if cfg.Extra["talk"].(map[string]any)["tts_provider"] != "openai" ||
		next.Extra["talk"].(map[string]any)["apiKey"] != "secret-canary" {
		t.Fatal("typed edit changed the source config or discarded credentials")
	}
	for _, invalid := range []ConfigDesktopChange{
		{Path: "talk.barge_in_sensitivity", Value: json.RawMessage(`1.1`)},
		{Path: "talk.apiKey", Value: json.RawMessage(`"new-secret"`)},
	} {
		if _, err := ApplyDesktopConfigChanges(next, []ConfigDesktopChange{invalid}); err == nil {
			t.Fatalf("accepted %s", invalid.Path)
		}
	}
}
