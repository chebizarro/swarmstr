package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"metiq/internal/config"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/userprofiles"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/policy"
	"metiq/internal/store/state"
	"metiq/pkg/metiqclient"
)

const (
	roleRead         = protocol.MethodScopeOperatorRead
	roleWrite        = protocol.MethodScopeOperatorWrite
	roleAdmin        = protocol.MethodScopeOperatorAdmin
	roleSessionsRead = protocol.MethodScopeOperatorSessionsRead
)

func roleCatalog(scopes ...string) map[string]any {
	return map[string]any{"owner": map[string]any{"scopes": scopes}, "reader": map[string]any{"scopes": []string{roleRead}}}
}

func TestRoleCeilingEnablementRequiresOwnerRecovery(t *testing.T) {
	h, _, path := desktopPatchFixture(t)
	store := h.deps.configState
	initial := store.Get()
	initial.Extra = copyRecord(initial.Extra)
	initial.Extra["gateway"] = map[string]any{"roles": roleCatalog(roleAdmin)}
	store.Set(initial)
	if err := config.WriteConfigFile(path, initial); err != nil {
		t.Fatal(err)
	}
	if _, err := h.deps.docsRepo.PutConfig(context.Background(), initial); err != nil {
		t.Fatal(err)
	}
	store.authority = newConfigAuthority(path, initial, config.Projection{}, "author")
	const enable = `[{"path":"control.enforce_user_roles","value":true}]`
	assertUnchanged := func() {
		t.Helper()
		saved, err := h.deps.docsRepo.GetConfig(context.Background())
		if err != nil || saved.Hash() != initial.Hash() || store.Get().Hash() != initial.Hash() || readConfigFileDoc(t, path).Hash() != initial.Hash() {
			t.Fatalf("rejected enablement changed state: %v", err)
		}
	}
	if _, err := submitDesktopPatch(h, initial.Hash(), "defer", enable); err == nil || !strings.Contains(err.Error(), "owner recovery") {
		t.Fatalf("wanted recovery rejection: %v", err)
	}
	assertUnchanged()
	_, err := h.Handle(context.Background(), nostruntime.ControlRPCInbound{Internal: true, Method: methods.MethodConfigSet, Params: json.RawMessage(`{"key":"control.enforce_user_roles","value":true}`)})
	if err == nil || !strings.Contains(err.Error(), "owner recovery") {
		t.Fatalf("legacy set bypassed recovery check: %v", err)
	}
	assertUnchanged()
	store.roleRecoveryPath = path
	write := store.authority.write
	store.authority.write = func(string, state.ConfigDoc, config.Projection) error { return errors.New("config file write failed") }
	if _, err := submitDesktopPatch(h, initial.Hash(), "defer", enable); err == nil {
		t.Fatal("expected failed durable commit")
	}
	assertUnchanged()
	store.authority.write = write
	if _, err := submitDesktopPatch(h, initial.Hash(), "defer", enable); err != nil {
		t.Fatal(err)
	}
	if !store.Get().Control.EnforceUserRoles {
		t.Fatal("flag not applied")
	}
	// A domain writer that prepared its update before activation must not
	// persist that old config and silently turn enforcement off again.
	_, err = commitPreparedRuntimeConfig(context.Background(), h.deps.docsRepo, store, initial.Hash(), initial)
	if !errors.Is(err, methods.ErrConfigConflict) {
		t.Fatalf("expected stale prepared update conflict: %v", err)
	}
	// The daemon account can recover even with no reachable WebSocket owner.
	if err := config.WriteConfigFile(path, initial); err != nil {
		t.Fatal(err)
	}
	if err := reloadRuntimeConfigFile(context.Background(), path, h.deps.docsRepo, store, normalizeAndValidateRuntimeConfigDoc); err != nil {
		t.Fatal(err)
	}
	assertUnchanged()
}

type roleDaemonFixture struct {
	bootstrapFixture
	runtime *gatewayws.Runtime
	handler controlRPCHandler
	connIDs chan string
	signer  catalogDeviceSigner
	token   string
	subject string
}

func newRoleDaemonFixture(t *testing.T, seed byte, token string) roleDaemonFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := baseConfigMutationDoc()
	var signer catalogDeviceSigner
	var subject string
	// The existing control ACL parser expects a valid Nostr pubkey, even
	// for a paired subject. Select a synthetic device that passes that ACL.
	for offset := byte(0); offset < 16; offset++ {
		signer = bootstrapFixtureSigner(seed + offset)
		key, err := signer.PublicKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(key)
		subject = hex.EncodeToString(digest[:])
		cfg.Control = state.ControlPolicy{EnforceUserRoles: true, RequireAuth: true, Admins: []state.ControlAdmin{{PubKey: subject, Methods: []string{"*"}}}}
		if policy.ValidateConfig(cfg) == nil {
			break
		}
	}
	if err := policy.ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Extra = map[string]any{
		"gateway": map[string]any{"roles": roleCatalog(roleAdmin, roleRead)},
		"pairing": map[string]any{"device_paired": []any{map[string]any{"device_id": subject, "tokens": map[string]any{"operator": map[string]any{"token": token, "scopes": []string{roleAdmin, roleWrite}}}}}},
	}
	if err := config.WriteConfigFile(path, cfg); err != nil {
		t.Fatal(err)
	}
	profiles, err := userprofiles.NewManagerAt(filepath.Join(t.TempDir(), "profiles.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profiles.EnsureForIdentity(subject); err != nil {
		t.Fatal(err)
	}
	owner := "owner"
	if _, err := profiles.SetRole(subject, &owner); err != nil {
		t.Fatal(err)
	}
	store := newRuntimeConfigStore(cfg)
	store.roleRecoveryPath = path
	repo := newParityDocs()
	h := newControlRPCHandler(controlRPCDeps{configState: store, docsRepo: repo, userProfiles: profiles})
	names := gatewayWSMethods(cfg)
	ids := make(chan string, 8)
	handle := gatewayWSControlHandler(h.Handle)
	rt, err := gatewayws.Start(ctx, gatewayws.RuntimeOptions{
		Addr: "127.0.0.1:0", Token: "shared-local-secret", Methods: names, MethodDescriptors: methods.MethodDescriptors(names),
		ValidateDeviceToken: gatewayDeviceTokenValidator(store), OperatorRolePolicy: gatewayRolePolicy(store, profiles),
		HandleRequest: func(ctx context.Context, frame protocol.RequestFrame) (any, *protocol.ErrorShape) {
			if frame.Method == methods.MethodUsersSelf {
				id, _ := gatewayws.ConnectionIDFromContext(ctx)
				ids <- id
			}
			return handle(ctx, frame)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	store.setOperatorPolicyChangeHook(rt.RecheckOperatorRoles)
	t.Cleanup(func() {
		if err := rt.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	return roleDaemonFixture{bootstrapFixture: bootstrapFixture{ctx: ctx, url: "ws://" + rt.Addr() + "/ws", config: store, docs: repo}, runtime: rt, handler: h, connIDs: ids, signer: signer, token: token, subject: subject}
}

func (f roleDaemonFixture) connect(t *testing.T) *metiqclient.Client {
	t.Helper()
	c, err := f.dial(f.signer, nil, metiqclient.Credentials{DeviceToken: f.token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func (f roleDaemonFixture) changeRole(t *testing.T, role string) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"profileId": f.subject, "role": role})
	if _, err := f.handler.Handle(f.ctx, nostruntime.ControlRPCInbound{Internal: true, Method: methods.MethodUsersSetRole, Params: params}); err != nil {
		t.Fatal(err)
	}
}

func waitRoleClose(t *testing.T, ctx context.Context, c *metiqclient.Client) {
	t.Helper()
	select {
	case <-c.Done():
	case <-ctx.Done():
		t.Fatal("role change did not close socket")
	}
}

func TestRoleCeilingRevokesLiveAdmission(t *testing.T) {
	for _, cause := range []string{"role write retires idle generation", "config reload retires idle generation", "request rechecks without hook", "private emit rechecks without hook"} {
		t.Run(cause, func(t *testing.T) {
			f := newRoleDaemonFixture(t, 17, "role-test-token")
			c := f.connect(t)
			if want := []string{roleAdmin, roleRead, roleSessionsRead}; !slices.Equal(c.Features().Scopes, want) {
				t.Fatalf("scopes=%v want %v", c.Features().Scopes, want)
			}
			if _, err := c.Call(f.ctx, methods.MethodUsersSelf, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
			connID := <-f.connIDs
			switch cause {
			case "role write retires idle generation":
				f.changeRole(t, "reader")
			case "config reload retires idle generation":
				doc := f.config.Get()
				doc.Extra = copyRecord(doc.Extra)
				doc.Extra["gateway"] = map[string]any{"roles": roleCatalog(roleRead)}
				if err := config.WriteConfigFile(f.config.roleRecoveryPath, doc); err != nil {
					t.Fatal(err)
				}
				if err := reloadRuntimeConfigFile(f.ctx, f.config.roleRecoveryPath, f.docs, f.config, normalizeAndValidateRuntimeConfigDoc); err != nil {
					t.Fatal(err)
				}
			case "request rechecks without hook":
				f.config.setOperatorPolicyChangeHook(nil)
				f.changeRole(t, "reader")
				if _, err := c.Call(f.ctx, methods.MethodUsersList, json.RawMessage(`{}`)); err == nil {
					t.Fatal("stale request was admitted")
				}
			case "private emit rechecks without hook":
				f.config.setOperatorPolicyChangeHook(nil)
				f.changeRole(t, "reader")
				if f.runtime.EmitToConnection(connID, "private-test", nil) {
					t.Fatal("stale event was admitted")
				}
			}
			waitRoleClose(t, f.ctx, c)
			c = f.connect(t)
			if want := []string{roleRead, roleSessionsRead}; !slices.Equal(c.Features().Scopes, want) {
				t.Fatalf("reconnected scopes=%v want %v", c.Features().Scopes, want)
			}
			_, err := c.Call(f.ctx, methods.MethodConfigDesktopPatch, json.RawMessage(`{}`))
			var gatewayErr *metiqclient.GatewayError
			if !errors.As(err, &gatewayErr) || !strings.Contains(string(gatewayErr.Details), "METHOD_SCOPE_REQUIRED") {
				t.Fatalf("expected scope denial, got %v", err)
			}
		})
	}
}

func TestRoleCeilingDeniesUnmappedOrMalformedRole(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		f := newRoleDaemonFixture(t, 23, "token-c")
		if malformed {
			next := f.config.Get()
			next.Extra = copyRecord(next.Extra)
			next.Extra["gateway"] = map[string]any{"roles": roleCatalog("operator.unknown")}
			if err := validateRoleConfig(next, f.config.roleRecoveryPath); err == nil {
				t.Fatal("malformed role catalog passed precommit validation")
			}
			f.config.Set(next) // Bypass the write guard to exercise fail-closed admission.
		} else if _, err := f.handler.deps.userProfiles.SetRole(f.subject, nil); err != nil {
			t.Fatal(err)
		}
		c, err := f.dial(f.signer, nil, metiqclient.Credentials{DeviceToken: f.token}, nil)
		if c != nil {
			c.Close()
			t.Fatal("unmapped or malformed role connected")
		}
		var rejection *metiqclient.GatewayError
		if !errors.As(err, &rejection) || !strings.Contains(string(rejection.Details), "OPERATOR_ROLE_DENIED") {
			t.Fatalf("expected explicit role denial: %v", err)
		}
	}
}

func TestRoleCeilingCrossDaemonDenial(t *testing.T) {
	a := newRoleDaemonFixture(t, 21, "token-a")
	b := newRoleDaemonFixture(t, 51, "token-b")
	if a.subject == b.subject {
		t.Fatal("expected distinct paired users")
	}
	for _, f := range []roleDaemonFixture{a, b} {
		c := f.connect(t)
		raw, err := c.Call(f.ctx, methods.MethodUsersSelf, json.RawMessage(`{}`))
		var result struct{ Profile userprofiles.Profile }
		if err != nil || json.Unmarshal(raw, &result) != nil || result.Profile.ID != f.subject {
			t.Fatalf("own context rejected: %s %v", raw, err)
		}
	}
	for _, pair := range [][2]roleDaemonFixture{{a, b}, {b, a}} {
		src, dst := pair[0], pair[1]
		for _, token := range []string{src.token, dst.token} {
			c, err := dst.dial(src.signer, nil, metiqclient.Credentials{DeviceToken: token}, nil)
			var gatewayErr *metiqclient.GatewayError
			if c != nil {
				c.Close()
			}
			if c != nil || !errors.As(err, &gatewayErr) {
				t.Fatalf("foreign device did not receive explicit denial: %v", err)
			}
		}
	}
}
