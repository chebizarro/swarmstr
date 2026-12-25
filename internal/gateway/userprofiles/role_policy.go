package userprofiles

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"metiq/internal/gateway/protocol"
	"metiq/internal/store/state"
)

var operatorScopes = []string{
	protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorApprovals,
	protocol.MethodScopeOperatorPairing, protocol.MethodScopeOperatorQuestions,
	protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorSessionsRead,
	protocol.MethodScopeOperatorWrite,
}

func gatewayRoles(cfg state.ConfigDoc) map[string]any {
	gateway, _ := cfg.Extra["gateway"].(map[string]any)
	roles, _ := gateway["roles"].(map[string]any)
	return roles
}

// ConfiguredRole also supports legacy metadata while enforcement is off.
func ConfiguredRole(cfg state.ConfigDoc, role string) bool {
	raw, found := gatewayRoles(cfg)[role]
	if !cfg.Control.EnforceUserRoles {
		return found
	}
	_, valid := roleScopes(raw)
	return validRoleName(role) && valid
}

// ValidateRoleCeilings validates the catalog only under the opt-in. Legacy
// role metadata remains compatible when enforcement is off.
func ValidateRoleCeilings(cfg state.ConfigDoc) error {
	if !cfg.Control.EnforceUserRoles {
		return nil
	}
	roles := gatewayRoles(cfg)
	if len(roles) == 0 {
		return errors.New("gateway.roles must define named scope ceilings")
	}
	for name, raw := range roles {
		if !validRoleName(name) {
			return errors.New("gateway.roles contains an invalid role name")
		}
		if _, ok := roleScopes(raw); !ok {
			return fmt.Errorf("gateway role %q must define an array of distinct operator scopes", name)
		}
	}
	return nil
}

func validRoleName(name string) bool {
	return name != "" && len(name) <= MaxRoleLength && strings.TrimSpace(name) == name
}

func roleScopes(raw any) ([]string, bool) {
	rec, _ := raw.(map[string]any)
	var scopes []string
	switch list := rec["scopes"].(type) {
	case []string:
		if list == nil {
			return nil, false
		}
		scopes = list
	case []any:
		if list == nil {
			return nil, false
		}
		for _, v := range list {
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			scopes = append(scopes, s)
		}
	default:
		return nil, false
	}
	seen := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		if !slices.Contains(operatorScopes, s) || seen[s] {
			return nil, false
		}
		seen[s] = true
	}
	return scopes, true
}

// EffectiveRoleGrant resolves the authenticated device subject without
// creating a profile. A missing or invalid role denies admission.
func (m *Manager) EffectiveRoleGrant(cfg state.ConfigDoc, subject string, credential, approved []string) (grant []string, role string, ok bool) {
	if m == nil || subject == "" {
		return nil, "", false
	}
	p, err := m.Get(subject)
	if err != nil || p.Role == nil || !validRoleName(*p.Role) {
		return nil, "", false
	}
	ceiling, ok := roleScopes(gatewayRoles(cfg)[*p.Role])
	if !ok {
		return nil, "", false
	}
	for _, s := range operatorScopes {
		if protocol.OperatorScopeAllows(s, credential) && protocol.OperatorScopeAllows(s, approved) && protocol.OperatorScopeAllows(s, ceiling) {
			grant = append(grant, s)
		}
	}
	return grant, *p.Role, true
}
