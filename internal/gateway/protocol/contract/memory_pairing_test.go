package contract_test

import (
	"encoding/json"
	"github.com/google/jsonschema-go/jsonschema"
	"testing"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
	"metiq/internal/policy"
)

func TestMemoryPairingGatewayContract(t *testing.T) {
	cases := []struct {
		method, input string
		bad           []string
	}{
		{methods.MethodMemorySyncConnectStart, `{"relays":["wss://relay.example"]}`, []string{`{"relays":[]}`, `{"relays":["ws://relay.example"]}`, `{"relays":["wss://relay.example"],"signerUri":"bunker://id"}`}},
		{methods.MethodMemorySyncDisconnect, `{}`, []string{`{"wipe":true}`}},
		{methods.MethodMemorySyncPairStart, `{"label":"device","relays":["wss://relay.example"]}`, []string{`{"passphrase":"canary"}`, `{"relays":null}`}},
		{methods.MethodMemorySyncPairAccept, `{"uri":"nostrpair://fixture"}`, []string{`{}`, `{"uri":"nostrpair://fixture","relays":["wss://relay.example"]}`}},
		{methods.MethodMemorySyncPairConfirm, `{"pairingId":"pair-1","matches":true,"passphrase":"not-a-log-value"}`, []string{`{"pairingId":"pair-1","passphrase":"canary"}`, `{"pairingId":"pair-1","matches":true,"passphrase":""}`}},
		{methods.MethodMemorySyncDevicesList, `{}`, []string{`{"agent":"other"}`}},
	}
	schema := loadSchema(t, "Request")
	for _, c := range cases {
		t.Run(c.method, func(t *testing.T) {
			d := methods.MethodDescriptors([]string{c.method})[0]
			if d.Scope != protocol.MethodScopeOperatorAdmin || d.ControlPlaneWrite || methods.ControlMethodReplayPolicy(c.method) != methods.ControlReplayNone || !policy.IsSensitiveControlMethod(c.method) {
				t.Fatal("incorrect method admission or replay policy")
			}
			frame := func(raw string) protocol.RequestFrame {
				return protocol.RequestFrame{Type: "req", ID: "1", Method: c.method, Params: json.RawMessage(raw)}
			}
			accepts(t, schema, frame(c.input))
			if _, err := methods.DecodeMemoryPairingParams(c.method, json.RawMessage(c.input)); err != nil {
				t.Fatal(err)
			}
			for _, raw := range c.bad {
				rejects(t, schema, frame(raw))
				if _, err := methods.DecodeMemoryPairingParams(c.method, json.RawMessage(raw)); err == nil {
					t.Fatal("accepted invalid params")
				}
			}
		})
	}
	event := func(raw string) protocol.EventFrame {
		return protocol.EventFrame{Type: "event", Event: ws.EventMemorySyncPairing, Payload: json.RawMessage(raw)}
	}
	push := loadSchema(t, "Event")
	accepts(t, push, event(`{"id":"p","kind":"pair","state":"compare","code":"123456","relays":["wss://relay.example"]}`))
	accepts(t, push, event(`{"id":"p","kind":"connect","state":"authorize","authUrl":"https://signer.example/auth","relays":["wss://relay.example"]}`))
	rejects(t, push, event(`{"id":"p","kind":"pair","state":"compare","code":"123456","relays":["wss://relay.example"],"passphrase":"canary"}`))
	rejects(t, push, event(`{"id":"p","kind":"pair","state":"compare","relays":["wss://relay.example"]}`))
	for def, payload := range map[string]string{
		"MemorySyncConnectStartResult": `{"connectId":"c","relays":["wss://relay.example"]}`,
		"MemorySyncDisconnectResult":   `{"state":"disconnected"}`,
		"MemorySyncPairStartResult":    `{"pairingId":"p","uri":"nostrpair://fixture","expiresAt":"2026-12-26T03:00:00Z","relays":["wss://relay.example"]}`,
		"MemorySyncPairAcceptResult":   `{"pairingId":"p","relays":["wss://relay.example"]}`,
		"MemorySyncPairConfirmResult":  `{"state":"transferring"}`,
		"MemorySyncDevicesListResult":  `{"devices":[{"id":"p","label":"travel","pairedAt":"2026-12-26T03:00:00Z"}]}`,
	} {
		accepts(t, loadSchema(t, def), json.RawMessage(payload))
	}
}

func rejects(t *testing.T, r *jsonschema.Resolved, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if r.Validate(wire) == nil {
		t.Fatalf("schema accepted invalid shape %s", raw)
	}
}
