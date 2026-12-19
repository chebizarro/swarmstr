package contractfixture

import (
	"encoding/json"
	"github.com/google/jsonschema-go/jsonschema"
)

// Schema resolves the frame schema, or one named payload definition, with
// internal references resolved against the same v4 schema document.
func Schema(def string) (*jsonschema.Resolved, error) {
	raw, err := Read("gateway.schema.json")
	if err != nil {
		return nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if def != "" {
		s.OneOf = nil
		s.Ref = "#/$defs/" + def
	}
	return s.Resolve(nil)
}
