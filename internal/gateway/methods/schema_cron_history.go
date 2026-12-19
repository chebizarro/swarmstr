package methods

import (
	"encoding/json"
	"fmt"
	"strings"
)

type CronHistoryRequest struct {
	ID      string  `json:"id"`
	RunID   *string `json:"runId"`
	RunAtMS *int64  `json:"runAtMs"`
	Cursor  *string `json:"cursor"`
	Limit   *int    `json:"limit"`
}

func DecodeCronHistoryParams(raw json.RawMessage) (CronHistoryRequest, error) {
	var r CronHistoryRequest
	if err := decodeClosedObject(MethodCronHistory, raw, &r); err != nil {
		return r, err
	}
	if strings.TrimSpace(r.ID) == "" || (r.RunID == nil && r.RunAtMS == nil) || (r.RunID != nil && strings.TrimSpace(*r.RunID) == "") || (r.RunAtMS != nil && (*r.RunAtMS < 0 || *r.RunAtMS > 8640000000000000)) || (r.Limit != nil && (*r.Limit < 1 || *r.Limit > 200)) || (r.Cursor != nil && (len(*r.Cursor) == 0 || len(*r.Cursor) > 8192)) {
		return r, fmt.Errorf("invalid cron.history params: id and exact runId or runAtMs are required")
	}
	return r, nil
}

type CronAcknowledgeFailureRequest struct {
	ID         string `json:"id"`
	FailedAtMS *int64 `json:"failedAtMs"`
	Adopt      *bool  `json:"adopt"`
}

func DecodeCronAcknowledgeFailureParams(raw json.RawMessage) (CronAcknowledgeFailureRequest, error) {
	var r CronAcknowledgeFailureRequest
	if err := decodeClosedObject(MethodCronAcknowledgeFailure, raw, &r); err != nil {
		return r, err
	}
	if strings.TrimSpace(r.ID) == "" || (r.FailedAtMS == nil) == (r.Adopt == nil) || (r.Adopt != nil && !*r.Adopt) || (r.FailedAtMS != nil && *r.FailedAtMS < 0) {
		return r, fmt.Errorf("invalid cron.acknowledgeFailure params: expected id and failedAtMs or adopt:true")
	}
	return r, nil
}
