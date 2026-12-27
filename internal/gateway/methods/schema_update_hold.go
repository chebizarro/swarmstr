package methods

import (
	"encoding/json"
	"errors"
)

type UpdateHoldRequest struct {
	Held *bool `json:"held"`
}

func DecodeUpdateHoldParams(raw json.RawMessage) (UpdateHoldRequest, error) {
	var req UpdateHoldRequest
	if err := decodeMemoryEditorParams(MethodUpdateHold, raw, &req, "held"); err != nil {
		return req, err
	}
	if req.Held == nil {
		return req, errors.New("update.hold requires held")
	}
	return req, nil
}
