package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"metiq/internal/store/state"
	"metiq/internal/tasks"
)

type TasksUpdateRequest struct {
	TaskID           string            `json:"task_id"`
	ExpectedRevision int               `json:"expected_revision"`
	Changes          tasks.TaskChanges `json:"changes"`
}

type PlansGetRequest struct {
	PlanID string `json:"plan_id"`
}

func DecodeTasksUpdateParams(raw json.RawMessage) (TasksUpdateRequest, error) {
	var req TasksUpdateRequest
	var wire struct {
		TaskID           string          `json:"task_id"`
		ExpectedRevision int             `json:"expected_revision"`
		Changes          json.RawMessage `json:"changes"`
	}
	if len(raw) > 32*1024 {
		return req, fmt.Errorf("tasks.update params exceed 32 KiB")
	}
	if err := decodeTaskEditObject(MethodTasksUpdate, raw, &wire, "task_id", "expected_revision", "changes"); err != nil {
		return req, err
	}
	req.TaskID = strings.TrimSpace(wire.TaskID)
	req.ExpectedRevision = wire.ExpectedRevision
	if req.TaskID == "" || len(req.TaskID) > 256 || req.ExpectedRevision < 1 || int64(req.ExpectedRevision) > 9007199254740991 {
		return req, fmt.Errorf("tasks.update requires a task_id and positive safe-integer expected_revision")
	}
	if err := decodeTaskEditObject(MethodTasksUpdate+" changes", wire.Changes, &req.Changes, "title", "instructions", "priority", "assigned_agent", "dependencies"); err != nil {
		return req, err
	}
	c := &req.Changes
	if c.Title == nil && c.Instructions == nil && c.Priority == nil && c.AssignedAgent == nil && c.Dependencies == nil {
		return req, fmt.Errorf("changes must not be empty")
	}
	if c.Title != nil {
		*c.Title = strings.TrimSpace(*c.Title)
		if *c.Title == "" || len(*c.Title) > 512 {
			return req, fmt.Errorf("title must contain 1–512 bytes")
		}
	}
	if c.Instructions != nil {
		if strings.TrimSpace(*c.Instructions) == "" || len(*c.Instructions) > 16384 {
			return req, fmt.Errorf("instructions must contain non-whitespace text and fit within 16 KiB")
		}
	}
	if c.Priority != nil {
		p, ok := state.ParseTaskPriority(string(*c.Priority))
		if !ok || p != *c.Priority {
			return req, fmt.Errorf("invalid priority")
		}
	}
	if c.AssignedAgent != nil {
		*c.AssignedAgent = normalizeAgentID(*c.AssignedAgent)
		if *c.AssignedAgent == "" || len(*c.AssignedAgent) > 64 {
			return req, fmt.Errorf("invalid assigned_agent")
		}
	}
	if c.Dependencies != nil {
		if len(*c.Dependencies) > 64 {
			return req, fmt.Errorf("at most 64 dependencies are allowed")
		}
		seen := map[string]bool{}
		for i, id := range *c.Dependencies {
			id = strings.TrimSpace(id)
			if id == "" || len(id) > 256 || seen[id] {
				return req, fmt.Errorf("invalid or duplicate dependency")
			}
			(*c.Dependencies)[i] = id
			seen[id] = true
		}
	}
	return req, nil
}

func DecodePlansGetParams(raw json.RawMessage) (PlansGetRequest, error) {
	var req PlansGetRequest
	if err := decodeTaskEditObject(MethodPlansGet, raw, &req, "plan_id"); err != nil {
		return req, err
	}
	req.PlanID = strings.TrimSpace(req.PlanID)
	if req.PlanID == "" || len(req.PlanID) > 256 {
		return req, fmt.Errorf("invalid plan_id")
	}
	return req, nil
}

// The generic decoder rejects unknown fields but encoding/json still accepts
// case-insensitive aliases and duplicates. Conditional patches require exact keys.
func decodeTaskEditObject(method string, raw json.RawMessage, dst any, keys ...string) error {
	if err := decodeClosedObject(method, raw, dst); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil {
		return err
	}
	allowed := make(map[string]bool, len(keys))
	for _, k := range keys {
		allowed[k] = true
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok || !allowed[name] {
			return fmt.Errorf("invalid %s params: unexpected or duplicate field %q", method, key)
		}
		delete(allowed, name)
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return err
		}
	}
	return nil
}
