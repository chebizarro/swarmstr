package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// DeviceIDFromRawPublicKey returns the lowercase hex SHA-256 of the decoded key.
// Callers validate the key type and size separately.
func DeviceIDFromRawPublicKey(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DeviceAuthPayloadV3 returns the exact bytes signed by the client and verified
// by the server. role is the effective role; scopes stay in wire order.
func DeviceAuthPayloadV3(device *ConnectDevice, connect ConnectParams, role string) string {
	var credential string
	if auth := connect.Auth; auth != nil {
		if auth.BootstrapToken != nil {
			credential = *auth.BootstrapToken
		} else {
			for _, value := range []string{auth.Token, auth.DeviceToken, auth.Password} {
				if credential = strings.TrimSpace(value); credential != "" {
					break
				}
			}
		}
	}
	return strings.Join([]string{
		"v3",
		strings.TrimSpace(device.ID),
		strings.TrimSpace(connect.Client.ID),
		strings.TrimSpace(connect.Client.Mode),
		strings.TrimSpace(role),
		strings.Join(connect.Scopes, ","),
		strconv.FormatInt(device.SignedAt, 10),
		credential,
		strings.TrimSpace(device.Nonce),
		normalizeDeviceMetadata(connect.Client.Platform),
		normalizeDeviceMetadata(connect.Client.DeviceFamily),
	}, "|")
}

func normalizeDeviceMetadata(v string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, strings.TrimSpace(v))
}
