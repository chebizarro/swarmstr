package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"metiq/internal/gateway/protocol"
	"metiq/pkg/metiqclient"
)

func fixtureDeviceID(t *testing.T, ctx context.Context, signer metiqclient.DeviceSigner) string {
	t.Helper()
	pub, err := signer.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return protocol.DeviceIDFromRawPublicKey(pub)
}

func connectionsPairingFixture(t *testing.T, ctx context.Context, config string) string {
	t.Helper()
	id := fixtureDeviceID(t, ctx, bootstrapFixtureSigner(44))
	var doc map[string]any
	if err := json.Unmarshal([]byte(config), &doc); err != nil {
		t.Fatal(err)
	}
	// The UI consumes a pending inbox; it does not create requests. Seed
	// pending records only, then exercise decisions through the live RPCs.
	now := time.Now().UnixMilli()
	extra, ok := doc["extra"].(map[string]any)
	if !ok {
		t.Fatal("live harness config omitted fixture extras")
	}
	extra["pairing"] = map[string]any{
		"node_pending": []map[string]any{
			{"request_id": "w72-approve-node", "node_id": id, "display_name": "Fixture node", "ts": now},
			{"request_id": "w72-reject-node", "node_id": "fixture-rejected-node", "ts": now},
		},
		"device_pending": []map[string]any{
			{"request_id": "w72-approve-device", "device_id": "fixture-approved-device", "role": "operator", "scopes": []string{"operator.read"}, "ts": now},
			{"request_id": "w72-reject-device", "device_id": "fixture-rejected-device", "role": "operator", "scopes": []string{"operator.read"}, "ts": now},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type livePairRow struct {
	DeviceID    string `json:"device_id"`
	NodeID      string `json:"node_id"`
	RequestID   string `json:"request_id"`
	Label       string `json:"label"`
	DisplayName string `json:"display_name"`
	Tokens      []struct {
		Role    string `json:"role"`
		Token   string `json:"token"`
		Revoked int64  `json:"revoked_at_ms"`
	} `json:"tokens"`
}

func testConnectionsPairing(t *testing.T, ctx context.Context, endpoint string, manager *metiqclient.Client) {
	t.Helper()
	for _, method := range []string{"device.pair.approve", "device.pair.list", "device.pair.reject",
		"device.pair.remove", "device.pair.rename", "device.token.revoke", "device.token.rotate",
		"node.pair.approve", "node.pair.list", "node.pair.reject", "node.pair.remove", "node.rename"} {
		if !slices.Contains(manager.Features().Methods, method) {
			t.Fatalf("manager grant omits %s", method)
		}
	}
	for _, event := range []string{"device.pair.changed", "node.pair.requested", "node.pair.resolved"} {
		if !slices.Contains(manager.Features().Events, event) {
			t.Fatalf("manager grant omits %s", event)
		}
	}
	call := func(c *metiqclient.Client, method string, params any, result any) {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := c.Call(ctx, method, raw)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if result != nil {
			if err := json.Unmarshal(payload, result); err != nil {
				t.Fatalf("%s: decode failed: %v", method, err)
			}
		}
	}
	list := func(method string, pending bool, match func(livePairRow) bool) *livePairRow {
		t.Helper()
		var result struct{ Pending, Paired []livePairRow }
		call(manager, method, struct{}{}, &result)
		rows := result.Paired
		if pending {
			rows = result.Pending
		}
		for _, row := range rows {
			if match(row) {
				return &row
			}
		}
		return nil
	}
	dial := func(role string, signer metiqclient.DeviceSigner, scopes []string, creds metiqclient.Credentials, store func(context.Context, string) error) (*metiqclient.Client, error) {
		return metiqclient.Dial(ctx, metiqclient.Options{
			MinProtocol: 4, MaxProtocol: 4, Endpoint: endpoint, Role: role, Scopes: scopes,
			Client:       metiqclient.ClientMetadata{ID: "connections-fixture", Version: "test", Platform: "test", Mode: role},
			DeviceSigner: signer, Credentials: func(context.Context) (metiqclient.Credentials, error) { return creds, nil },
			StoreDeviceToken: store,
		})
	}
	expectConnect := func(role string, signer metiqclient.DeviceSigner, scopes []string, token, rejectCode string) {
		t.Helper()
		client, err := dial(role, signer, scopes, metiqclient.Credentials{DeviceToken: token}, nil)
		if err == nil {
			client.Close()
			if rejectCode != "" {
				t.Fatalf("%s: credential unexpectedly admitted", role)
			}
			return
		}
		var gateway *metiqclient.GatewayError
		var detail struct{ Code string }
		if rejectCode == "" || !errors.As(err, &gateway) || gateway.Method != "connect" ||
			json.Unmarshal(gateway.Details, &detail) != nil || detail.Code != rejectCode {
			t.Fatalf("%s credential: expected rejection %q, got %v (%s)", role, rejectCode, err, detail.Code)
		}
	}
	device := bootstrapFixtureSigner(43)
	deviceID := fixtureDeviceID(t, ctx, device)
	read := []string{"operator.read"}
	var code struct{ Code string }
	// A local shared-secret issuer's code is intentionally bound to its
	// signing device. Follow the native local-profile bootstrap sequence.
	localIssuer, err := dial("operator", device, []string{"operator.admin", "operator.read"}, metiqclient.Credentials{Token: "contract-fixture-shared"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	call(localIssuer, "device.pair.code", map[string]any{"scopes": read}, &code)
	localIssuer.Close()
	if code.Code == "" {
		t.Fatal("missing device setup code")
	}
	var original string
	paired, err := dial("operator", device, read, metiqclient.Credentials{BootstrapToken: code.Code}, func(_ context.Context, token string) error {
		original = token
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer paired.Close()
	matchDevice := func(row livePairRow) bool { return row.DeviceID == deviceID }
	checkDevice := func(label string, revoked bool) {
		t.Helper()
		row := list("device.pair.list", false, matchDevice)
		if row == nil || label != "" && row.Label != label || len(row.Tokens) != 1 ||
			row.Tokens[0].Role != "operator" || row.Tokens[0].Token != "" || (row.Tokens[0].Revoked != 0) != revoked {
			t.Fatal("device list did not show the expected redacted token and label")
		}
	}
	if original == "" {
		t.Fatal("bootstrap did not issue a device token")
	}
	checkDevice("", false)
	expectConnect("operator", device, read, original, "")
	for _, decision := range []string{"approve", "reject"} {
		id := "w72-" + decision + "-device"
		match := func(row livePairRow) bool { return row.RequestID == id }
		if list("device.pair.list", true, match) == nil {
			t.Fatalf("%s fixture device request missing", decision)
		}
		call(manager, "device.pair."+decision, map[string]string{"request_id": id}, nil)
		if list("device.pair.list", true, match) != nil {
			t.Fatalf("%s device request remains pending", decision)
		}
		stateID := "fixture-rejected-device"
		if decision == "approve" {
			stateID = "fixture-approved-device"
		}
		paired := list("device.pair.list", false, func(row livePairRow) bool { return row.DeviceID == stateID })
		if (paired != nil) != (decision == "approve") {
			t.Fatalf("%s device request produced unexpected paired state", decision)
		}
	}
	call(manager, "device.pair.rename", map[string]string{"device_id": deviceID, "label": "Renamed fixture device"}, nil)
	checkDevice("Renamed fixture device", false)
	tokenParams := map[string]string{"device_id": deviceID, "role": "operator"}
	var rotated struct{ Token string }
	call(manager, "device.token.rotate", tokenParams, &rotated)
	if rotated.Token == "" || rotated.Token == original {
		t.Fatal("rotation did not issue a replacement credential")
	}
	expectConnect("operator", device, read, rotated.Token, "")
	call(manager, "device.token.revoke", tokenParams, nil)
	checkDevice("Renamed fixture device", true)
	expectConnect("operator", device, read, rotated.Token, "DEVICE_AUTH_TOKEN_MISMATCH")
	call(manager, "device.pair.remove", map[string]string{"device_id": deviceID}, nil)
	if list("device.pair.list", false, matchDevice) != nil {
		t.Fatal("removed device still listed")
	}
	expectConnect("operator", device, read, rotated.Token, "DEVICE_AUTH_NOT_PAIRED")
	t.Log("verified second device setup, rename, rotation, revocation and removal; approved and rejected fixture requests")

	node := bootstrapFixtureSigner(44)
	nodeID := fixtureDeviceID(t, ctx, node)
	matchNode := func(row livePairRow) bool { return row.NodeID == nodeID }
	row := list("node.pair.list", true, matchNode)
	if row == nil || row.RequestID != "w72-approve-node" {
		t.Fatal("fixture node request missing from pending list")
	}
	call(manager, "node.pair.reject", map[string]string{"request_id": "w72-reject-node"}, nil)
	if list("node.pair.list", true, func(row livePairRow) bool { return row.RequestID == "w72-reject-node" }) != nil {
		t.Fatal("rejected node request remains pending")
	}
	var approval struct {
		Node struct{ Token string }
	}
	call(manager, "node.pair.approve", map[string]string{"request_id": row.RequestID}, &approval)
	if approval.Node.Token == "" || list("node.pair.list", true, matchNode) != nil {
		t.Fatal("node approval did not clear the request and issue a credential")
	}
	if row := list("node.pair.list", false, matchNode); row == nil || row.DisplayName != "Fixture node" {
		t.Fatal("approved node missing from paired list")
	}
	expectConnect("node", node, nil, approval.Node.Token, "")
	call(manager, "node.rename", map[string]string{"node_id": nodeID, "name": "Renamed fixture node"}, nil)
	if row := list("node.pair.list", false, matchNode); row == nil || row.DisplayName != "Renamed fixture node" {
		t.Fatal("node list did not show renamed node")
	}
	call(manager, "node.pair.remove", map[string]string{"node_id": nodeID}, nil)
	if list("node.pair.list", false, matchNode) != nil {
		t.Fatal("removed node still listed")
	}
	expectConnect("node", node, nil, approval.Node.Token, "DEVICE_AUTH_NOT_PAIRED")
	t.Log("verified seeded pending node approval, rejection, rename, removal and credential rejection")
}
