package ws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"metiq/internal/gateway/protocol"
)

func (r *Runtime) redeemBootstrapConnect(ctx context.Context, req *http.Request, p protocol.ConnectParams, nonce string) (authDecision, string, *protocol.ErrorShape) {
	rejected := protocol.NewError(protocol.ErrorCodeInvalidRequest, "bootstrap pairing rejected", map[string]any{"code": "BOOTSTRAP_TOKEN_REJECTED"})
	auth := p.Auth
	if r.opts.RedeemBootstrapToken == nil || auth == nil || auth.BootstrapToken == nil ||
		*auth.BootstrapToken == "" || auth.Token != "" || auth.DeviceToken != "" || auth.Password != "" ||
		len(p.Scopes) == 0 || (p.Role != "" && !strings.EqualFold(p.Role, "operator")) {
		return authDecision{}, "", rejected
	}
	decision := authDecision{Method: "bootstrap-token", Role: "operator"}
	// Never reserve or consume a code until the presented key has proved possession
	// over this connection's challenge and the exact bootstrap credential/scopes.
	if shape := r.validateDevicePolicy(req, p, nonce, decision); shape != nil {
		return authDecision{}, "", shape
	}
	token, err := r.opts.RedeemBootstrapToken(ctx, p)
	if err != nil || token == "" {
		return authDecision{}, "", rejected
	}
	decision.OK = true
	decision.Scopes = normalizedScopes(p.Scopes)
	decision.ScopesEnforced = true
	decision.Subject = strings.TrimSpace(p.Device.ID)
	digest := sha256.Sum256([]byte(token))
	decision.CredentialID = hex.EncodeToString(digest[:])
	return decision, token, nil
}
