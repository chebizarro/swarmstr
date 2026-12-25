package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

const defPrefix = "#/$defs/"

// The curated Request/Event rules own request and payload bindings. Successful
// responses lack a method discriminator, so the manifest owns result bindings.
func addSchemas(t *tables, raw []byte) error {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return err
	}
	if _, err := schema.Resolve(nil); err != nil {
		return fmt.Errorf("desktop gateway schema: %w", err)
	}
	req, event := schema.Defs["Request"], schema.Defs["Event"]
	if req == nil || event == nil {
		return fmt.Errorf("gateway schema needs Request and Event definitions")
	}
	type binding struct {
		name     string
		required bool
	}
	bindings := func(s *jsonschema.Schema, selector, payload string) (map[string]binding, error) {
		out := map[string]binding{}
		for _, rule := range s.AllOf {
			if rule.If == nil || rule.Then == nil {
				continue
			}
			match, p := rule.If.Properties[selector], rule.Then.Properties[payload]
			if match == nil || match.Const == nil || p == nil {
				continue
			}
			name, ok := (*match.Const).(string)
			if !ok {
				continue
			}
			if !strings.HasPrefix(p.Ref, defPrefix) {
				return nil, fmt.Errorf("%s %s schema must reference a curated definition", name, payload)
			}
			if _, exists := out[name]; exists {
				return nil, fmt.Errorf("duplicate schema binding for %s", name)
			}
			out[name] = binding{strings.TrimPrefix(p.Ref, defPrefix), slices.Contains(rule.Then.Required, payload)}
		}
		return out, nil
	}
	requests, err := bindings(req, "method", "params")
	if err != nil {
		return err
	}
	events, err := bindings(event, "event", "payload")
	if err != nil {
		return err
	}
	// Preserve original JSON, including keywords that native validators may use.
	var original struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &original); err != nil {
		return err
	}
	used := map[string]string{}
	var include func(string) error
	include = func(name string) error {
		if name == "" {
			return nil
		}
		if _, ok := used[name]; ok {
			return nil
		}
		rule, ok := original.Defs[name]
		if !ok {
			return fmt.Errorf("unknown gateway schema definition %q", name)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, rule); err != nil {
			return err
		}
		used[name] = compact.String()
		var value any
		if err := json.Unmarshal(rule, &value); err != nil {
			return err
		}
		return visitRefs(value, func(ref string) error {
			dependency, ok := strings.CutPrefix(ref, defPrefix)
			if !ok {
				return fmt.Errorf("%s: unsupported non-definition reference %q", name, ref)
			}
			return include(dependency)
		})
	}
	for i := range t.Methods {
		m := &t.Methods[i]
		m.RequestDef, m.ParamsRequired = requests[m.Name].name, requests[m.Name].required
		for _, def := range []string{m.RequestDef, m.ResultDef} {
			if err := include(def); err != nil {
				return fmt.Errorf("%s: %w", m.Name, err)
			}
		}
	}
	for i := range t.Events {
		e := &t.Events[i]
		e.PayloadDef = events[e.Name].name
		if err := include(e.PayloadDef); err != nil {
			return fmt.Errorf("%s: %w", e.Name, err)
		}
	}
	for _, name := range sortedKeys(used) {
		t.Schemas = append(t.Schemas, schemaRow{name, used[name]})
	}
	return nil
}

func visitRefs(value any, use func(string) error) error {
	switch x := value.(type) {
	case map[string]any:
		for k, v := range x {
			if k == "$ref" {
				ref, ok := v.(string)
				if !ok {
					return fmt.Errorf("invalid schema reference")
				}
				if err := use(ref); err != nil {
					return err
				}
			} else if err := visitRefs(v, use); err != nil {
				return err
			}
		}
	case []any:
		for _, v := range x {
			if err := visitRefs(v, use); err != nil {
				return err
			}
		}
	}
	return nil
}
