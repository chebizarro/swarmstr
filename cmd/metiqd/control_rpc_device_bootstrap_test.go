package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

type bootstrapFixture struct {
	ctx    context.Context
	url    string
	config *runtimeConfigStore
	docs   *state.DocsRepository
}

func newBootstrapFixture(t *testing.T) bootstrapFixture {
	t.Helper()
	cfg := minimalOpenCfg()
	cfg.Control.RequireAuth = true // the loopback bootstrap path does not need a pre-existing device ACL
	return newBootstrapFixtureWithConfig(t, cfg, nil)
}

func newBootstrapFixtureWithConfig(t *testing.T, cfg state.ConfigDoc, dm nostruntime.DMTransport) bootstrapFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	config := newRuntimeConfigStore(cfg)
	docs := newParityDocs()
	h := newControlRPCHandler(controlRPCDeps{docsRepo: docs, configState: config, dmBus: dm})
	names := gatewayWSMethods(cfg)
	r, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Token: "shared-local-secret", Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
		ValidateDeviceToken: gatewayDeviceTokenValidator(config), RedeemBootstrapToken: gatewayBootstrapRedeemer(config, docs), HandleRequest: gatewayWSControlHandler(h.Handle),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	return bootstrapFixture{ctx: ctx, url: "ws://" + r.Addr() + "/ws", config: config, docs: docs}
}

func bootstrapFixtureSigner(n byte) catalogDeviceSigner {
	seed := make([]byte, ed25519.SeedSize)
	seed[0] = n
	return catalogDeviceSigner(ed25519.NewKeyFromSeed(seed))
}

func (f bootstrapFixture) dial(s catalogDeviceSigner, scopes []string, creds metiqclient.Credentials, store func(context.Context, string) error) (*metiqclient.Client, error) {
	return metiqclient.Dial(f.ctx, metiqclient.Options{
		Endpoint: f.url, Client: metiqclient.ClientMetadata{ID: "metiq-test-app", Version: "test", Platform: "test", Mode: "app"}, Role: "operator", Scopes: scopes, DeviceSigner: s,
		Credentials: func(context.Context) (metiqclient.Credentials, error) { return creds, nil }, StoreDeviceToken: store,
	})
}

func (f bootstrapFixture) issue(t *testing.T, c *metiqclient.Client, scopes ...string) string {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"scopes": scopes})
	out, err := c.Call(f.ctx, methods.MethodDevicePairCode, params)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Code        string
		ExpiresAtMs int64
	}
	if err := json.Unmarshal(out, &result); err != nil || result.Code == "" || result.ExpiresAtMs <= time.Now().UnixMilli() {
		t.Fatal("invalid pairing code response")
	}
	return result.Code
}

func (f bootstrapFixture) localIssuer(t *testing.T, s catalogDeviceSigner) *metiqclient.Client {
	t.Helper()
	c, err := f.dial(s, []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead}, metiqclient.Credentials{Token: "shared-local-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func requireRejectedBootstrap(t *testing.T, c *metiqclient.Client, err error) {
	t.Helper()
	if c != nil {
		c.Close()
		t.Fatal("bootstrap unexpectedly accepted")
	}
	var rejection *metiqclient.GatewayError
	if !errors.As(err, &rejection) || rejection.Message != "bootstrap pairing rejected" {
		t.Fatalf("expected a bootstrap denial, got %v", err)
	}
}

func TestPairedGatewayChatWithDefaultControlACL(t *testing.T) {
	owner := newMainTestKeyer(t)
	pub, err := owner.GetPublicKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultRuntimeConfigDoc([]string{"ws://127.0.0.1:1"}, pub.Hex())
	// No real DM or relay traffic in this authorization matrix.
	f := newBootstrapFixtureWithConfig(t, cfg, stubDMTransport{})
	openIssuer := func(signer catalogDeviceSigner) *metiqclient.Client {
		t.Helper()
		issuer, err := f.dial(signer, []string{protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite}, metiqclient.Credentials{Token: "shared-local-secret"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { issuer.Close() })
		return issuer
	}
	pair := func(seed byte, scopes ...string) (*metiqclient.Client, string) {
		t.Helper()
		signer := bootstrapFixtureSigner(seed)
		issuer := openIssuer(signer)
		code := f.issue(t, issuer, scopes...)
		var token string
		conn, err := f.dial(signer, scopes, metiqclient.Credentials{BootstrapToken: code}, func(_ context.Context, value string) error { token = value; return nil })
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		conn, err = f.dial(signer, scopes, metiqclient.Credentials{DeviceToken: token}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		key, err := signer.PublicKey(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return conn, protocol.DeviceIDFromRawPublicKey(key)
	}
	requireCode := func(err error, code string) {
		t.Helper()
		var gatewayErr *metiqclient.GatewayError
		var details struct {
			Code string `json:"code"`
		}
		if !errors.As(err, &gatewayErr) || json.Unmarshal(gatewayErr.Details, &details) != nil || details.Code != code {
			t.Fatalf("expected %s, got %v", code, err)
		}
	}
	chat := json.RawMessage(`{"to":"` + pub.Hex() + `","text":"fixture chat"}`)
	reader, _ := pair(53, protocol.MethodScopeOperatorRead)
	_, err = reader.Call(f.ctx, methods.MethodChatSend, chat)
	requireCode(err, "METHOD_SCOPE_REQUIRED")

	writer, deviceID := pair(54, protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorWrite)
	if _, err := writer.Call(f.ctx, methods.MethodChatSend, chat); err != nil {
		t.Fatalf("paired writer with default ACL: %v", err)
	}
	abort := json.RawMessage(`{"session_id":"fixture"}`)
	_, err = writer.Call(f.ctx, methods.MethodChatAbort, abort)
	requireCode(err, "CONTROL_ADMIN_ACL_REQUIRED")

	cfg = f.config.Get()
	cfg.Control.Admins = append(slices.Clone(cfg.Control.Admins), state.ControlAdmin{PubKey: deviceID, Methods: []string{methods.MethodChatAbort}})
	f.config.Set(cfg)
	_, err = writer.Call(f.ctx, methods.MethodChatAbort, abort)
	requireCode(err, "CONTROL_ADMIN_ACL_REQUIRED")

	cfg.Control.Admins = append(slices.Clone(cfg.Control.Admins), state.ControlAdmin{DeviceID: deviceID, Methods: []string{methods.MethodChatAbort}})
	f.config.Set(cfg)
	if _, err := writer.Call(f.ctx, methods.MethodChatAbort, abort); err != nil {
		t.Fatalf("paired writer's explicit sensitive grant: %v", err)
	}
	shared := openIssuer(bootstrapFixtureSigner(55))
	if _, err := shared.Call(f.ctx, methods.MethodChatSend, chat); err == nil || !strings.Contains(err.Error(), "caller is not an admin") {
		t.Fatalf("shared token escaped legacy ACL: %v", err)
	}
}

func TestHelloOKDeliversDeviceToken(t *testing.T) {
	f := newBootstrapFixture(t)
	s := bootstrapFixtureSigner(1)
	issuer := f.localIssuer(t, s)
	code := f.issue(t, issuer, protocol.MethodScopeOperatorRead)
	issuer.Close()
	var token string
	c, err := f.dial(s, []string{protocol.MethodScopeOperatorRead}, metiqclient.Credentials{BootstrapToken: code}, func(_ context.Context, v string) error { token = v; return nil })
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if token == "" || token == code {
		t.Fatal("hello-ok did not deliver a distinct device credential")
	}
	durable, err := f.docs.GetConfig(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	devices := toRecordSlice(pairingData(durable)["device_paired"])
	if len(devices) != 1 || getString(operatorDeviceToken(devices[0]), "token") != token {
		t.Fatal("delivered device credential not persisted")
	}
	resumed, err := f.dial(s, []string{protocol.MethodScopeOperatorRead}, metiqclient.Credentials{DeviceToken: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close() // an ordinary reconnect does not re-deliver any device token
	if !slices.Equal(resumed.Features().Scopes, []string{protocol.MethodScopeOperatorRead}) {
		t.Fatal("device scope was not preserved")
	}
}

func TestBootstrapTokenSingleUse(t *testing.T) {
	f := newBootstrapFixture(t)
	scopes := []string{protocol.MethodScopeOperatorRead}
	code, _, err := f.config.deviceBootstrap.issue(scopes, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		c   *metiqclient.Client
		err error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for i := byte(1); i <= 2; i++ {
		go func(i byte) {
			<-start
			c, err := f.dial(bootstrapFixtureSigner(i), scopes, metiqclient.Credentials{BootstrapToken: code}, func(context.Context, string) error { return nil })
			results <- outcome{c, err}
		}(i)
	}
	close(start)
	success := 0
	for range 2 {
		r := <-results
		if r.err == nil {
			success++
			r.c.Close()
		} else {
			requireRejectedBootstrap(t, r.c, r.err)
		}
	}
	if success != 1 {
		t.Fatalf("redeemed %d times", success)
	}
	if got := toRecordSlice(pairingData(f.config.Get())["device_paired"]); len(got) != 1 {
		t.Fatalf("paired %d devices", len(got))
	}
}

func TestBootstrapTokenExpired(t *testing.T) {
	f := newBootstrapFixture(t)
	scopes := []string{protocol.MethodScopeOperatorRead}
	code, _, err := f.config.deviceBootstrap.issue(scopes, "", time.Now().Add(-deviceBootstrapTTL))
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.dial(bootstrapFixtureSigner(1), scopes, metiqclient.Credentials{BootstrapToken: code}, func(context.Context, string) error { return nil })
	requireRejectedBootstrap(t, c, err)
	if len(toRecordSlice(pairingData(f.config.Get())["device_paired"])) != 0 {
		t.Fatal("expired code paired a device")
	}
}

func TestBootstrapTokenScopeBound(t *testing.T) {
	f := newBootstrapFixture(t)
	s := bootstrapFixtureSigner(1)
	issuer := f.localIssuer(t, s)
	scopes := []string{protocol.MethodScopeOperatorRead}
	if _, err := issuer.Call(f.ctx, methods.MethodDevicePairCode, json.RawMessage(`{"scopes":["operator.write"]}`)); err == nil {
		t.Fatal("issuer delegated a scope it did not have")
	}
	code := f.issue(t, issuer, scopes...)
	store := func(context.Context, string) error { return nil }
	creds := metiqclient.Credentials{BootstrapToken: code}
	c, err := f.dial(s, []string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorAdmin}, creds, store)
	requireRejectedBootstrap(t, c, err)
	c, err = f.dial(bootstrapFixtureSigner(2), scopes, creds, store)
	requireRejectedBootstrap(t, c, err) // local shared-token issue is bound to the issuing device
	c, err = f.dial(s, scopes, creds, store)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !slices.Equal(c.Features().Scopes, scopes) {
		t.Fatal("hello-ok escalated the approved scopes")
	}
	if _, err := c.Call(f.ctx, methods.MethodDevicePairCode, json.RawMessage(`{"scopes":["operator.read"]}`)); err == nil {
		t.Fatal("read-only device issued a code")
	}
}
