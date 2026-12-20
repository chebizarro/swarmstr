package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	gatewayws "metiq/internal/gateway/ws"
	nostruntime "metiq/internal/nostr/runtime"
	"metiq/internal/store/state"
)

const scopeUpgradeTTL = 10 * time.Minute

func deviceCredentialID(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func operatorDeviceToken(record map[string]any) map[string]any {
	tokens, _ := record["tokens"].(map[string]any)
	entry, _ := tokens["operator"].(map[string]any)
	if getInt64(entry, "revoked_at_ms") > 0 {
		return nil
	}
	return entry
}

func pairedOperatorDevice(pairing map[string]any, device string) map[string]any {
	for _, record := range toRecordSlice(pairing["device_paired"]) {
		if getString(record, "device_id") == device {
			return record
		}
	}
	return nil
}

func (h controlRPCHandler) handleScopeUpgradeRPC(ctx context.Context, in nostruntime.ControlRPCInbound, method string) (nostruntime.ControlRPCResult, bool, error) {
	var result nostruntime.ControlRPCResult
	if method != methods.MethodDeviceScopesRequestUpgrade && method != methods.MethodDeviceScopesWaitUpgrade {
		return result, false, nil
	}
	p, ok := gatewayws.PrincipalFromContext(ctx)
	if !ok || !p.Authenticated || p.Role != "operator" || p.Method != "device-token" || p.Subject == "" || p.PubKey != p.Subject || p.DeviceCredentialID == "" {
		return result, true, fmt.Errorf("forbidden: a paired operator device is required")
	}
	if h.deps.configState == nil || h.deps.docsRepo == nil {
		return result, true, fmt.Errorf("pairing state unavailable")
	}
	if method == methods.MethodDeviceScopesWaitUpgrade {
		req, err := methods.DecodeDeviceScopeUpgradeWaitParams(in.Params)
		if err != nil {
			return result, true, err
		}
		result.Result, err = waitDeviceScopeUpgrade(ctx, h.deps.configState, p, req.RequestID)
		return result, true, err
	}
	req, err := methods.DecodeDeviceScopeUpgradeParams(in.Params)
	if err != nil {
		return result, true, err
	}
	result.Result, err = requestDeviceScopeUpgrade(ctx, h.deps.docsRepo, h.deps.configState, p, req.Scopes, func(requestID string) {
		h.deps.services.emitWSEvent(gatewayws.EventDevicePairRequested, map[string]any{"requestId": requestID, "deviceId": p.Subject, "role": "operator", "scopes": req.Scopes})
	})
	return result, true, err
}

func requestDeviceScopeUpgrade(ctx context.Context, docs *state.DocsRepository, cfg *runtimeConfigStore, p gatewayws.ControlPrincipal, scopes []string, notify func(string)) (map[string]any, error) {
	if !scopesAllow(p.Scopes, scopes) {
		return nil, fmt.Errorf("requested scopes must include current scopes")
	}
	var created string
	result, err := applyPairingConfigUpdate(ctx, docs, cfg, func(pairing map[string]any) (map[string]any, map[string]any, error) {
		device := pairedOperatorDevice(pairing, p.Subject)
		token := operatorDeviceToken(device)
		if token == nil || deviceCredentialID(getString(token, "token")) != p.DeviceCredentialID {
			return nil, nil, fmt.Errorf("forbidden: device credential changed")
		}
		granted := getStringSlice(token, "scopes")
		if len(granted) == 0 {
			granted = getStringSlice(device, "approved_scopes")
		}
		if !scopesAllow(granted, scopes) {
			return nil, nil, fmt.Errorf("requested scopes must preserve the device grant")
		}
		if scopesAllow(scopes, granted) {
			return nil, nil, fmt.Errorf("device credential already grants requested scopes")
		}
		now := time.Now().UnixMilli()
		pending := toRecordSlice(pairing["device_pending"])
		next := make([]map[string]any, 0, len(pending)+1)
		for _, item := range pending {
			expiry := getInt64(item, "scope_upgrade_expires_ms")
			if expiry != 0 && (expiry <= now || getString(item, "device_id") == p.Subject) {
				continue
			}
			next = append(next, item)
		}
		if len(next) >= 256 {
			return nil, nil, fmt.Errorf("pairing request capacity exceeded")
		}
		created = uuid.NewString()
		item := map[string]any{"request_id": created, "device_id": p.Subject, "role": "operator", "scopes": scopes, "ts": now, "scope_upgrade_expires_ms": now + scopeUpgradeTTL.Milliseconds(), "scope_upgrade_credential_id": p.DeviceCredentialID}
		for _, key := range []string{"label", "public_key", "display_name", "platform", "device_family", "client_id", "client_mode"} {
			if value, ok := device[key]; ok {
				item[key] = value
			}
		}
		pairing["device_pending"] = append(next, item)
		return pairing, map[string]any{"requestId": created}, nil
	})
	if err == nil && notify != nil {
		notify(created)
	}
	return result, err
}

// The wait reads pairing state and never grants scopes. Receipt fields are
// stored on the token record so a subsequent rotation/revocation invalidates
// them. The credential binding prevents a different login from redeeming it.
func waitDeviceScopeUpgrade(ctx context.Context, cfg *runtimeConfigStore, p gatewayws.ControlPrincipal, id string) (map[string]any, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		snapshot, changed := cfg.pairingSnapshot()
		pairing := pairingData(snapshot)
		token := operatorDeviceToken(pairedOperatorDevice(pairing, p.Subject))
		if token == nil {
			return nil, state.ErrNotFound
		}
		now := time.Now().UnixMilli()
		if getString(token, "scope_upgrade_request_id") == id && getString(token, "scope_upgrade_credential_id") == p.DeviceCredentialID && getInt64(token, "scope_upgrade_expires_ms") > now {
			switch getString(token, "scope_upgrade_status") {
			case "rejected":
				return map[string]any{"status": "rejected"}, nil
			case "approved":
				return map[string]any{"status": "approved", "deviceToken": getString(token, "token"), "scopes": getStringSlice(token, "scopes")}, nil
			}
			return nil, state.ErrNotFound
		}
		if deviceCredentialID(getString(token, "token")) != p.DeviceCredentialID {
			return nil, state.ErrNotFound
		}
		var expires int64
		for _, pending := range toRecordSlice(pairing["device_pending"]) {
			if getString(pending, "request_id") == id && getString(pending, "device_id") == p.Subject && getString(pending, "scope_upgrade_credential_id") == p.DeviceCredentialID {
				expires = getInt64(pending, "scope_upgrade_expires_ms")
				break
			}
		}
		if expires <= now {
			return nil, state.ErrNotFound
		}
		timer := time.NewTimer(time.Until(time.UnixMilli(expires)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
			return nil, state.ErrNotFound
		}
	}
}

func stampScopeUpgradeReceipt(token, request map[string]any, status string) {
	token["scope_upgrade_status"] = status
	token["scope_upgrade_request_id"] = getString(request, "request_id")
	token["scope_upgrade_credential_id"] = getString(request, "scope_upgrade_credential_id")
	token["scope_upgrade_expires_ms"] = getInt64(request, "scope_upgrade_expires_ms")
}

func authorizeScopeUpgradeApproval(ctx context.Context, pairing, request map[string]any, now int64) error {
	if expires := getInt64(request, "scope_upgrade_expires_ms"); expires != 0 {
		if expires <= now {
			return state.ErrNotFound
		}
		device := getString(request, "device_id")
		p, ok := gatewayws.PrincipalFromContext(ctx)
		if ok && (!p.Authenticated || p.Subject == device || (p.ScopesEnforced && !scopesAllow([]string{protocol.MethodScopeOperatorAdmin}, p.Scopes))) {
			return fmt.Errorf("forbidden: another administrator must approve a scope upgrade")
		}
		token := operatorDeviceToken(pairedOperatorDevice(pairing, device))
		if token == nil || deviceCredentialID(getString(token, "token")) != getString(request, "scope_upgrade_credential_id") {
			return state.ErrNotFound
		}
	}
	return nil
}
