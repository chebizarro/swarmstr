package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"metiq/internal/config"
)

const (
	MethodMemorySyncConnectStart = "memory.sync.connect.start"
	MethodMemorySyncDisconnect   = "memory.sync.disconnect"
	MethodMemorySyncPairStart    = "memory.sync.pair.start"
	MethodMemorySyncPairAccept   = "memory.sync.pair.accept"
	MethodMemorySyncPairConfirm  = "memory.sync.pair.confirm"
	MethodMemorySyncDevicesList  = "memory.sync.devices.list"
)

type MemoryPairingRequest struct {
	SignerURI  string
	URI        string
	Label      string
	Relays     []string
	PairingID  string
	Matches    bool
	Passphrase string
}

type MemoryPairingParamError struct{ Field string }

func (e *MemoryPairingParamError) Error() string { return fmt.Sprintf("invalid %s", e.Field) }

// DecodeMemoryPairingParams does not include submitted values in errors.
func DecodeMemoryPairingParams(method string, raw json.RawMessage) (MemoryPairingRequest, error) {
	var req MemoryPairingRequest
	invalid := func(field string) (MemoryPairingRequest, error) {
		return MemoryPairingRequest{}, &MemoryPairingParamError{Field: field}
	}
	var fields map[string]json.RawMessage
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return invalid("params")
	}
	allowed := map[string]any{}
	var required []string
	switch method {
	case MethodMemorySyncConnectStart:
		allowed["signerUri"], allowed["label"], allowed["relays"] = &req.SignerURI, &req.Label, &req.Relays
	case MethodMemorySyncPairStart:
		allowed["label"], allowed["relays"] = &req.Label, &req.Relays
	case MethodMemorySyncPairAccept:
		allowed["uri"], allowed["label"] = &req.URI, &req.Label
		required = []string{"uri"}
	case MethodMemorySyncPairConfirm:
		allowed["pairingId"], allowed["matches"], allowed["passphrase"] = &req.PairingID, &req.Matches, &req.Passphrase
		required = []string{"pairingId", "matches", "passphrase"}
	case MethodMemorySyncDisconnect, MethodMemorySyncDevicesList:
	default:
		return invalid("method")
	}
	for k, v := range fields {
		out, ok := allowed[k]
		if !ok {
			return invalid("params")
		}
		if bytes.Equal(v, []byte("null")) || json.Unmarshal(v, out) != nil {
			return invalid(k)
		}
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return invalid(name)
		}
	}
	if req.Relays != nil && (req.SignerURI != "" || config.ValidateMemoryPairingRelays(req.Relays) != nil) {
		return invalid("relays")
	}
	if _, present := fields["signerUri"]; present && (req.SignerURI == "" || len(req.SignerURI) > 8192) {
		return invalid("signerUri")
	}
	if method == MethodMemorySyncPairAccept && (req.URI == "" || len(req.URI) > 2048) {
		return invalid("uri")
	}
	if len(req.Label) > 256 {
		return invalid("label")
	}
	if method == MethodMemorySyncPairConfirm {
		if req.PairingID == "" || len(req.PairingID) > 128 {
			return invalid("pairingId")
		}
		if len(req.Passphrase) > 1024 || (req.Matches && req.Passphrase == "") {
			return invalid("passphrase")
		}
	}
	return req, nil
}

type MemorySyncConnectResult struct {
	ConnectID string   `json:"connectId"`
	URI       string   `json:"uri,omitempty"`
	Relays    []string `json:"relays"`
}
type MemorySyncPairResult struct {
	PairingID string     `json:"pairingId"`
	URI       string     `json:"uri,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Relays    []string   `json:"relays"`
}
type MemorySyncStateResult struct {
	State string `json:"state"`
}
type MemorySyncDevice struct {
	ID       string    `json:"id"`
	Label    string    `json:"label"`
	PairedAt time.Time `json:"pairedAt"`
}
type MemorySyncDevicesResult struct {
	Devices []MemorySyncDevice `json:"devices"`
}
type MemorySyncPairingEvent struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	State         string   `json:"state"`
	Relays        []string `json:"relays"`
	Code          string   `json:"code,omitempty"`
	AuthURL       string   `json:"authUrl,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	IgnoredOffers uint64   `json:"ignoredOffers,omitempty"`
}
