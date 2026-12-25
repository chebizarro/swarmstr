package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

const deviceBootstrapTTL = 10 * time.Minute
const maxDeviceBootstrapCodes = 256

var errDeviceBootstrapRejected = errors.New("bootstrap pairing rejected")

type deviceBootstrapGrant struct {
	scopes      []string
	boundDevice string
	expires     time.Time
}

// Codes live only for this daemon generation; durable state contains only
// completed pairings. A failed persistence attempt burns the claimed code.
type deviceBootstrapCodes struct {
	mu     sync.Mutex
	grants map[string]deviceBootstrapGrant
}

func (b *deviceBootstrapCodes) issue(scopes []string, boundDevice string, now time.Time) (string, time.Time, error) {
	if err := methods.ValidateDeviceOperatorScopes(scopes); err != nil {
		return "", time.Time{}, err
	}
	code, err := randomToken()
	if err != nil {
		return "", time.Time{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.grants == nil {
		b.grants = make(map[string]deviceBootstrapGrant)
	}
	maps.DeleteFunc(b.grants, func(_ string, g deviceBootstrapGrant) bool { return !now.Before(g.expires) })
	if len(b.grants) >= maxDeviceBootstrapCodes {
		return "", time.Time{}, fmt.Errorf("pairing code capacity exceeded")
	}
	expires := now.Add(deviceBootstrapTTL)
	key := deviceCredentialID(code)
	if _, exists := b.grants[key]; exists {
		return "", time.Time{}, fmt.Errorf("pairing code collision")
	}
	b.grants[key] = deviceBootstrapGrant{scopes: slices.Clone(scopes), boundDevice: boundDevice, expires: expires}
	return code, expires, nil
}

func (b *deviceBootstrapCodes) claim(code, device string, scopes []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := deviceCredentialID(code)
	grant, ok := b.grants[id]
	if !ok {
		return false
	}
	if !time.Now().Before(grant.expires) {
		delete(b.grants, id)
		return false
	}
	if grant.boundDevice != "" && grant.boundDevice != device || !scopesAllow(scopes, grant.scopes) {
		return false
	}
	delete(b.grants, id)
	return true
}

// Only the existing shared credential and a signed device on a local
// connection may bootstrap without a preexisting control-ACL entry.
func localDeviceBootstrapIssuer(ctx context.Context, p gatewayws.ControlPrincipal) bool {
	local := gatewayws.LocalConnectionFromContext(ctx)
	return local && p.Authenticated && p.SharedTokenAuthenticated && p.Method == "device" &&
		p.Role == "operator" && p.PubKey != "" && p.Subject == p.PubKey
}

func (h controlRPCHandler) issueDevicePairCode(ctx context.Context, in nostruntime.ControlRPCInbound) (nostruntime.ControlRPCResult, error) {
	var out nostruntime.ControlRPCResult
	p, ok := gatewayws.PrincipalFromContext(ctx)
	if !ok || !p.Authenticated || p.Role != "operator" || !p.ScopesEnforced || !slices.Contains(p.Scopes, protocol.MethodScopeOperatorAdmin) {
		return out, fmt.Errorf("forbidden: pairing code issuance requires an authorized operator.admin connection")
	}
	local := localDeviceBootstrapIssuer(ctx, p)
	if !local && (p.Subject == "" || (p.SharedTokenAuthenticated && p.Method != "nip98")) {
		return out, fmt.Errorf("forbidden: remote pairing code issuance requires an identified operator")
	}
	if h.deps.configState == nil || h.deps.docsRepo == nil {
		return out, fmt.Errorf("pairing unavailable")
	}
	req, err := methods.DecodeDevicePairCodeParams(in.Params)
	if err != nil {
		return out, err
	}
	if !scopesAllow(req.Scopes, p.Scopes) {
		return out, fmt.Errorf("forbidden: requested scopes exceed the issuing operator grant")
	}
	boundDevice := ""
	if local {
		boundDevice = p.PubKey
	}
	code, expiry, err := h.deps.configState.deviceBootstrap.issue(req.Scopes, boundDevice, time.Now())
	if err != nil {
		return out, err
	}
	out.Result = map[string]any{"code": code, "expiresAtMs": expiry.UnixMilli(), "scopes": req.Scopes}
	return out, nil
}

func gatewayBootstrapRedeemer(cfg *runtimeConfigStore, docs *state.DocsRepository) func(context.Context, protocol.ConnectParams) (string, error) {
	return func(ctx context.Context, p protocol.ConnectParams) (string, error) {
		if cfg == nil || docs == nil || p.Device == nil || p.Auth == nil || p.Auth.BootstrapToken == nil {
			return "", errDeviceBootstrapRejected
		}
		if err := methods.ValidateDeviceOperatorScopes(p.Scopes); err != nil {
			return "", errDeviceBootstrapRejected
		}
		deviceID := strings.TrimSpace(p.Device.ID)
		if deviceID == "" {
			return "", errDeviceBootstrapRejected
		}
		token, err := randomToken()
		if err != nil {
			return "", err
		}
		_, err = applyPairingConfigUpdate(ctx, docs, cfg, func(pairing map[string]any) (map[string]any, map[string]any, error) {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			// Bootstrap creates a new subject without a role. Reject under
			// the config commit lock before consuming the pairing code.
			if cfg.Get().Control.EnforceUserRoles || !cfg.deviceBootstrap.claim(*p.Auth.BootstrapToken, deviceID, p.Scopes) {
				return nil, nil, errDeviceBootstrapRejected
			}
			if pairedOperatorDevice(pairing, deviceID) != nil {
				return nil, nil, errDeviceBootstrapRejected
			}
			for _, node := range toRecordSlice(pairing["node_paired"]) {
				if getString(node, "node_id") == deviceID {
					return nil, nil, errDeviceBootstrapRejected
				}
			}
			now := time.Now().UnixMilli()
			scopes := slices.Clone(p.Scopes)
			record := map[string]any{
				"device_id": deviceID, "public_key": p.Device.PublicKey, "role": "operator",
				"display_name": p.Client.DisplayName, "platform": p.Client.Platform,
				"approved_scopes": scopes, "scopes": scopes, "created_at_ms": now, "approved_at_ms": now,
				"tokens": map[string]any{"operator": map[string]any{"token": token, "role": "operator", "scopes": scopes, "created_at_ms": now}},
			}
			pairing["device_paired"] = append(toRecordSlice(pairing["device_paired"]), record)
			return pairing, nil, nil
		})
		if err != nil {
			return "", err
		}
		return token, nil
	}
}
