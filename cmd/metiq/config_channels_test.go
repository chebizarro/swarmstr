package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigValidateCompiledChannelKinds(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		kind  string
		valid bool
	}{
		{"bluebubbles", true}, {"imessage", true}, {"qqbot", true}, {"nextcloud-talk", true}, {"unregistered-fixture-kind", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			file := filepath.Join(home, tc.kind+".json")
			if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"relays":{"read":["wss://fixture.invalid"],"write":["wss://fixture.invalid"]},"nostr_channels":{"fixture":{"kind":%q}}}`, tc.kind)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := runConfigValidate([]string{"--path", file}); (err == nil) != tc.valid {
				t.Fatalf("config validate: %v, want accepted=%t", err, tc.valid)
			}
		})
	}
}
