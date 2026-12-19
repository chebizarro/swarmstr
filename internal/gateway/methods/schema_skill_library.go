package methods

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	MethodSkillsLibraryList     = "skills.library.list"
	MethodSkillsLibraryRead     = "skills.library.read"
	MethodSkillsLibrarySave     = "skills.library.save"
	MethodSkillsLibraryMutate   = "skills.library.mutate"
	MethodSkillsLibraryActivate = "skills.library.activate"
	MethodSkillsLibraryImport   = "skills.library.import"
	MethodSkillsLibraryUpload   = "skills.library.upload"
)

var libraryID = regexp.MustCompile(`^[a-f0-9-]{36}$`)
var libraryRevision = regexp.MustCompile(`^[a-f0-9]{64}$`)
var librarySlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func DecodeSkillLibraryParams(method string, raw json.RawMessage) (map[string]json.RawMessage, error) {
	invalid := fmt.Errorf("invalid %s params", method)
	var fields map[string]json.RawMessage
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &fields) != nil {
		return nil, invalid
	}
	allowed := map[string]bool{}
	take := func(k string) { allowed[k] = true }
	str := func(k string, required bool, check func(string) bool) bool {
		take(k)
		v, ok := fields[k]
		if !ok {
			return !required
		}
		var s *string
		return json.Unmarshal(v, &s) == nil && s != nil && check(*s)
	}
	nonempty := func(max int) func(string) bool {
		return func(s string) bool { return strings.TrimSpace(s) != "" && len([]rune(s)) <= max }
	}
	enum := func(values ...string) func(string) bool {
		return func(s string) bool {
			for _, v := range values {
				if s == v {
					return true
				}
			}
			return false
		}
	}
	integer := func(k string, min, max int64) bool {
		take(k)
		var n *int64
		return json.Unmarshal(fields[k], &n) == nil && n != nil && *n >= min && *n <= max
	}
	session := func(required bool) bool { return str("sessionKey", required, nonempty(512)) }
	id := func(required bool) bool { return str("skillId", required, libraryID.MatchString) }
	rev := func(required bool) bool { return str("revision", required, libraryRevision.MatchString) }
	action := func(actions ...string) bool { return str("action", true, enum(actions...)) }
	value := func(k string) string { var v string; _ = json.Unmarshal(fields[k], &v); return v }
	valid := false
	switch method {
	case MethodSkillsLibraryList:
		valid = session(false) && str("scope", false, enum("mine", "team", "all"))
	case MethodSkillsLibraryRead:
		valid = id(true) && rev(false) && session(false) && (fields["sessionKey"] == nil || fields["revision"] != nil)
	case MethodSkillsLibrarySave:
		valid = id(false) && str("slug", true, librarySlug.MatchString) && str("content", true, nonempty(1<<20))
		take("expectedRevision")
		if fields["skillId"] == nil {
			valid = valid && bytes.Equal(fields["expectedRevision"], []byte("null"))
		} else {
			valid = valid && str("expectedRevision", true, libraryRevision.MatchString)
		}
		take("files")
		take("retainFiles")
		if v := fields["retainFiles"]; v != nil {
			var list []string
			if json.Unmarshal(v, &list) != nil || list == nil || len(list) > 255 {
				return nil, invalid
			}
			for _, name := range list {
				if !nonempty(512)(name) {
					return nil, invalid
				}
			}
		}
		if v := fields["files"]; v != nil {
			var list []json.RawMessage
			if json.Unmarshal(v, &list) != nil || list == nil || len(list) > 255 {
				return nil, invalid
			}
			for _, v := range list {
				var file struct {
					Path       string  `json:"path"`
					Content    *string `json:"content"`
					Encoding   *string `json:"encoding"`
					Executable *bool   `json:"executable"`
				}
				if decodeClosedObject(method, v, &file) != nil || !nonempty(512)(file.Path) || file.Content == nil || len(*file.Content) > 1398104 ||
					(file.Encoding != nil && !enum("base64", "utf8")(*file.Encoding)) {
					return nil, invalid
				}
			}
		}
	case MethodSkillsLibraryMutate:
		valid = id(true) && str("expectedRevision", true, libraryRevision.MatchString) &&
			action("share", "unshare", "transfer", "remove", "enable", "disable", "rollback") && rev(false)
		valid = valid && ((value("action") == "rollback") == (fields["revision"] != nil))
	case MethodSkillsLibraryActivate:
		valid = session(true) && action("attach", "detach", "refresh") && id(value("action") != "refresh") && rev(false)
		valid = valid && (fields["revision"] == nil || value("action") == "attach")
	case MethodSkillsLibraryImport:
		take("source")
		var source struct {
			Kind    string  `json:"kind"`
			Slug    string  `json:"slug"`
			Version *string `json:"version"`
		}
		valid = str("slug", true, librarySlug.MatchString) && decodeClosedObject(method, fields["source"], &source) == nil &&
			source.Kind == "clawhub" && nonempty(256)(source.Slug) && (source.Version == nil || nonempty(128)(*source.Version))
	case MethodSkillsLibraryUpload:
		if !action("begin", "chunk", "commit") {
			return nil, invalid
		}
		switch value("action") {
		case "begin":
			valid = str("slug", true, librarySlug.MatchString) && integer("sizeBytes", 1, 8<<20) && str("sha256", true, libraryRevision.MatchString)
		case "chunk":
			valid = str("uploadId", true, libraryID.MatchString) && integer("offset", 0, 8<<20) && str("data", true, nonempty(350000))
		case "commit":
			valid = str("uploadId", true, libraryID.MatchString)
		}
	}
	if !valid {
		return nil, invalid
	}
	for k := range fields {
		if !allowed[k] {
			return nil, invalid
		}
	}
	return fields, nil
}
