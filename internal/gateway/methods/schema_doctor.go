package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type DiagnosticsDoctorRequest struct{}

func DecodeDiagnosticsDoctorParams(params json.RawMessage) (DiagnosticsDoctorRequest, error) {
	params = bytes.TrimSpace(params)
	if len(params) > 0 && params[0] != '{' {
		return DiagnosticsDoctorRequest{}, fmt.Errorf("invalid params")
	}
	return decodeMethodParams[DiagnosticsDoctorRequest](params)
}
