package config

import "testing"

func TestMemoryGraphSyncLoadAndRelayAdmission(t *testing.T) {
	for _, test := range []struct {
		json  string
		valid bool
	}{
		{`{"memory":{"graph_sync":{"enabled":true}}}`, true},
		{`{"memory":{"graph_sync":{"enabled":true,"relays":["ws://127.0.0.1:1234","ws://[::1]:1234","wss://public.example"]}}}`, true},
		{`{"memory":{"graph_sync":{"relays":["ws://public.example"]}}}`, false},
		{`{"memory":{"graph_sync":{"relays":["ws://localhost.public.example"]}}}`, false},
		{`{"memory":{"graph_sync":{"enabled":"true"}}}`, false},
		{`{"memory":{"graph_sync":{"enabled":null}}}`, false},
		{`{"memory":{"graph_sync":{"typo":true}}}`, false},
	} {
		if _, err := ParseConfigBytes([]byte(test.json), ".json"); (err == nil) != test.valid {
			t.Fatalf("%s: %v", test.json, err)
		}
	}
	c := MemoryGraphSyncConfig{Enabled: true}
	h, err := c.Resolve(nil)
	if err != nil || h.Enabled || h.Reason != "no_memory_relays" {
		t.Fatalf("no relays: %+v %v", h, err)
	}
	h, err = c.Resolve([]string{"wss://agent.example"})
	if err != nil || !h.Enabled || len(h.Relays) != 1 {
		t.Fatalf("agent relays: %+v %v", h, err)
	}
	c.Relays = []string{"wss://other.example"}
	h, err = c.Resolve([]string{"wss://agent.example"})
	if err != nil || !h.Enabled || h.Reason != "no_agent_relay_overlap" {
		t.Fatalf("override: %+v %v", h, err)
	}
}
