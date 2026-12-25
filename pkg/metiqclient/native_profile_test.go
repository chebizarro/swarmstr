package metiqclient

import (
	"encoding/json"
	"maps"
	"os"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

func TestNativeProfileVectors(t *testing.T) {
	const assets = "../../docs/protocols/schema/gateway-v4/"
	read := func(name string, dst any) {
		t.Helper()
		raw, err := os.ReadFile(assets + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var schema jsonschema.Schema
	read("native-profile.schema.json", &schema)
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Profiles       map[string]map[string]any
		Endpoints      struct{ Accept, Reject []string }
		RejectProfiles []struct {
			Name, Base string
			Changes    map[string]any
		} `json:"reject_profiles"`
		Layouts []struct{ Platform, V1, V2 string } `json:"storage_layouts"`
		Storage []struct {
			Name           string
			Files          []struct{ Directory, Profile string }
			Legacy, Merged []string
			Error          string
		} `json:"storage_cases"`
	}
	read("vectors/native_profile.json", &vectors)
	profile := func(t *testing.T, name string) map[string]any {
		t.Helper()
		p, ok := vectors.Profiles[name]
		if !ok {
			t.Fatalf("unknown profile %q", name)
		}
		return p
	}
	check := func(t *testing.T, p map[string]any, accept bool) {
		t.Helper()
		if err := resolved.Validate(p); (err == nil) != accept {
			t.Errorf("validate %+v: %v; want accepted=%t", p, err, accept)
		}
	}
	for name, p := range vectors.Profiles {
		t.Run(name, func(t *testing.T) { check(t, p, true) })
	}
	for _, group := range []struct {
		endpoints []string
		accept    bool
	}{{vectors.Endpoints.Accept, true}, {vectors.Endpoints.Reject, false}} {
		for _, endpoint := range group.endpoints {
			t.Run(endpoint, func(t *testing.T) {
				p := maps.Clone(profile(t, "v2_wss"))
				p["endpoint"] = endpoint
				check(t, p, group.accept)
			})
		}
	}
	for _, tc := range vectors.RejectProfiles {
		t.Run(tc.Name, func(t *testing.T) {
			p := maps.Clone(profile(t, tc.Base))
			for k, v := range tc.Changes {
				if v == nil {
					delete(p, k)
				} else {
					p[k] = v
				}
			}
			check(t, p, false)
		})
	}

	// Reference storage checks for the shared vectors, not client store tests.
	for _, layout := range vectors.Layouts {
		if path.Dir(layout.V1) != "." || layout.V2 != layout.V1+"-v2" {
			t.Fatalf("not sibling directories: %q and %q", layout.V1, layout.V2)
		}
		dirs := strings.NewReplacer("v1", layout.V1, "v2", layout.V2)
		for _, tc := range vectors.Storage {
			t.Run(layout.Platform+"/"+tc.Name, func(t *testing.T) {
				seen := make(map[string]map[string]any)
				var legacy, merged []string
				var gotError string
				for _, file := range tc.Files {
					p := profile(t, file.Profile)
					dir := dirs.Replace(file.Directory)
					switch {
					case dir == layout.V1 && p["schema_version"] == float64(1):
						legacy = append(legacy, file.Profile)
					case dir == layout.V2 && p["schema_version"] == float64(2):
					default:
						gotError = "wrong_directory"
					}
					if gotError != "" {
						break
					}
					id := p["id"].(string)
					if previous, ok := seen[id]; ok {
						if !reflect.DeepEqual(previous, p) {
							gotError = "duplicate_id"
							break
						}
						continue
					}
					seen[id] = p
					merged = append(merged, file.Profile)
				}
				if gotError != tc.Error || !reflect.DeepEqual(legacy, tc.Legacy) ||
					(gotError == "" && !reflect.DeepEqual(merged, tc.Merged)) {
					t.Errorf("got legacy=%v merged=%v error=%q; want legacy=%v merged=%v error=%q", legacy, merged, gotError, tc.Legacy, tc.Merged, tc.Error)
				}
			})
		}
	}
}
