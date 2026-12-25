package methods

import (
	"encoding/json"
	"testing"
)

func TestCatalogInstallSelectors(t *testing.T) {
	for _, tc := range []struct {
		params string
		ok     bool
	}{
		{`{"catalog_id":"weather","catalog_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, true},
		{`{"plugin_id":"weather","install":{"source":"path"}}`, true},
		{`{"catalog_id":"weather","plugin_id":"remote","install":{"source":"git"}}`, false},
		{`{"catalog_id":"../weather","catalog_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, false},
		{`{"catalog_id":"weather"}`, false},
		{`{"catalog_id":"weather","url":"https://example.invalid"}`, false},
	} {
		request, err := DecodePluginsInstallParams(json.RawMessage(tc.params))
		if err == nil {
			_, err = request.Normalize()
		}
		if (err == nil) != tc.ok {
			t.Errorf("plugins.install %s: %v", tc.params, err)
		}
	}
	for _, tc := range []struct {
		params string
		ok     bool
	}{
		{`{"skill_key":"search","install_id":"tool","catalog_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, true},
		{`{"name":"Search","install_id":"tool"}`, true},
		{`{"skill_key":"search","name":"other","install_id":"tool"}`, false},
		{`{"skill_key":"search"}`, false},
		{`{"skill_key":"search","install_id":"tool"}`, false},
		{`{"install_id":"tool"}`, false},
	} {
		request, err := DecodeSkillsInstallParams(json.RawMessage(tc.params))
		if err == nil {
			_, err = request.Normalize()
		}
		if (err == nil) != tc.ok {
			t.Errorf("skills.install %s: %v", tc.params, err)
		}
	}
}
