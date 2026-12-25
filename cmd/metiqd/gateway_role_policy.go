package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"metiq/internal/config"
	"metiq/internal/gateway/userprofiles"
	"metiq/internal/gateway/ws"
	"metiq/internal/store/state"
)

// The daemon account's local config file is the recovery authority. Opening
// the actual file read/write verifies that it is usable by that account; an
// RPC-supplied path, a relay-only config, or a non-regular file is not proof.
// The existing file reload (or restart on that file) can disable enforcement
// independently of any operator credential, profile, or gateway ACL.
func validateRoleConfig(next state.ConfigDoc, recoveryPath string) error {
	if !next.Control.EnforceUserRoles {
		return nil
	}
	if err := userprofiles.ValidateRoleCeilings(next); err != nil {
		return err
	}
	unavailable := errors.New("enforcing user roles requires a writable local runtime config file for owner recovery")
	if !filepath.IsAbs(recoveryPath) {
		return unavailable
	}
	if _, err := config.ValidateConfigWritePath(recoveryPath); err != nil {
		return unavailable
	}
	info, err := os.Lstat(recoveryPath)
	if err != nil || !info.Mode().IsRegular() {
		return unavailable
	}
	file, err := os.OpenFile(recoveryPath, os.O_RDWR, 0)
	if err != nil {
		return unavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return unavailable
	}
	// Verify that the recovery file parses and that disabling the flag is not a
	// managed-setting violation in the proposed configuration.
	raw, err := io.ReadAll(file)
	if err != nil {
		return unavailable
	}
	if _, err := config.ParseConfigBytes(raw, filepath.Ext(recoveryPath)); err != nil {
		return unavailable
	}
	disabled := next
	disabled.Control.EnforceUserRoles = false
	return config.EnforceManagedSettings(next, disabled)
}

func gatewayRolePolicy(store *runtimeConfigStore, profiles *userprofiles.Manager) ws.OperatorRolePolicy {
	return func(p ws.ControlPrincipal) (ws.RoleGrant, bool) {
		cfg := store.Get()
		if !cfg.Control.EnforceUserRoles {
			return ws.RoleGrant{}, true
		}
		if !p.Authenticated || p.Method != "device-token" || p.Subject == "" || p.Subject != p.PubKey || p.DeviceCredentialID == "" {
			return ws.RoleGrant{}, false
		}
		record := pairedOperatorDevice(pairingData(cfg), p.Subject)
		tokens, _ := record["tokens"].(map[string]any)
		entry, _ := tokens["operator"].(map[string]any)
		token := getString(entry, "token")
		if token == "" || deviceCredentialID(token) != p.DeviceCredentialID || getInt64(entry, "revoked_at_ms") > 0 {
			return ws.RoleGrant{}, false
		}
		approved := getStringSlice(entry, "scopes")
		if len(approved) == 0 {
			approved = getStringSlice(record, "approved_scopes")
		}
		scopes, role, ok := profiles.EffectiveRoleGrant(cfg, p.Subject, p.Scopes, approved)
		return ws.RoleGrant{Role: role, Scopes: scopes}, ok
	}
}
