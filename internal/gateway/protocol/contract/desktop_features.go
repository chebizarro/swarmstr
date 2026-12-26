// Package contract generates the native desktop contract tables from the v4
// manifest, curated schema, and daemon admission registries.
package contract

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"metiq/internal/extensions/whatsappweb"
	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/gateway/ws"
)

const desktopSchemaDir = "docs/protocols/schema/gateway-v4"

//go:embed desktop_templates/*
var desktopTemplates embed.FS

type manifest struct {
	Version, Protocol                     int
	PriorBaseline                         string
	PlannedMethods, PlannedEvents, Routes []string
	ResultDefs                            map[string]string
	Features                              []feature
}

type feature struct {
	ID, Route, GrantPredicate, OfflineMode, Status, Note string
	Methods, Events                                      []string
	MinimumDaemonBuild                                   *string
	PlatformExceptions                                   map[string]string
	AllScopes                                            []string `json:"-"`
}

type methodRow struct {
	ID, Name, Registration, Scope, RequestDef, ResultDef string
	ParamsRequired                                       bool
}
type eventRow struct {
	ID, Name, Registration, PayloadDef string
}
type schemaRow struct{ Name, JSON string }
type tables struct {
	manifest
	Methods []methodRow
	Events  []eventRow
	Schemas []schemaRow
}

var identifier = regexp.MustCompile(`^[a-z][A-Za-z0-9]*([._-][a-zA-Z0-9]+)*$`)
var buildVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// WS-owned builtins and optional adapter names are added to the core registry.
// Match the daemon's exclusion of Nostr-envelope-only RPCs from WebSocket.
func desktopMethodCatalog() (map[string]protocol.MethodDescriptor, map[string]bool) {
	names := methods.WithMemoryPairingMethods(methods.WithMemorySyncMethods(methods.WithMemoryEditorMethods(methods.SupportedMethods())))
	names = append(names, ws.MethodEventsList, ws.MethodEventsSubscribe, ws.MethodEventsUnsubscribe)
	extension := map[string]bool{}
	for _, m := range (&whatsappweb.Plugin{}).GatewayMethods() {
		extension[m.Method] = true
		names = append(names, m.Method)
	}
	byName := map[string]protocol.MethodDescriptor{}
	for _, d := range methods.MethodDescriptors(names) {
		if !strings.HasPrefix(d.Name, "soulfactory.") {
			byName[d.Name] = d
		}
	}
	return byName, extension
}

func loadTables(root string) (tables, error) {
	var t tables
	raw, err := os.ReadFile(filepath.Join(root, desktopSchemaDir, "desktop-features.json"))
	if err != nil {
		return t, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t.manifest); err != nil {
		return t, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return t, fmt.Errorf("trailing data in desktop manifest")
	}
	schema, err := os.ReadFile(filepath.Join(root, desktopSchemaDir, "gateway.schema.json"))
	if err != nil {
		return t, err
	}
	err = populateTables(&t, schema)
	return t, err
}

func populateTables(t *tables, schema []byte) error {
	if t.Version != 1 || t.Protocol != 4 || !buildVersion.MatchString(t.PriorBaseline) || len(t.Features) == 0 || len(t.Routes) == 0 {
		return fmt.Errorf("invalid desktop manifest header")
	}
	for _, values := range [][]string{t.Routes, t.PlannedEvents, t.PlannedMethods} {
		if err := checkIDs(values); err != nil {
			return err
		}
	}
	descriptors, extension := desktopMethodCatalog()
	methodRows, eventRows := map[string]methodRow{}, map[string]eventRow{}
	featureIDs := []string{}
	for i := range t.Features {
		f := &t.Features[i]
		featureIDs = append(featureIDs, f.ID)
		if !slices.Contains(t.Routes, f.Route) || f.Methods == nil || f.Events == nil || f.PlatformExceptions == nil {
			return fmt.Errorf("%s: missing capability sets, route, or platform exceptions", f.ID)
		}
		for platform, reason := range f.PlatformExceptions {
			if !slices.Contains([]string{"linux", "macos", "windows"}, platform) || strings.TrimSpace(reason) == "" {
				return fmt.Errorf("%s: invalid platform exception", f.ID)
			}
		}
		for _, values := range [][]string{f.Methods, f.Events} {
			if err := checkIDs(values); err != nil {
				return fmt.Errorf("%s: %w", f.ID, err)
			}
		}
		if !slices.Contains([]string{"online", "snapshot", "outbox", "pending-edit", "local"}, f.OfflineMode) {
			return fmt.Errorf("%s: invalid offline mode", f.ID)
		}
		if !slices.Contains([]string{"operator", "setup", "local", "separate-transport"}, f.GrantPredicate) {
			return fmt.Errorf("%s: invalid grant predicate", f.ID)
		}
		if (f.Status == "local") != (f.OfflineMode == "local") || (f.Status == "local") != (f.GrantPredicate == "local") || ((f.GrantPredicate == "local" || f.GrantPredicate == "separate-transport") && len(f.Methods)+len(f.Events) != 0) {
			return fmt.Errorf("%s: invalid local/transport policy", f.ID)
		}
		scopes := map[string]bool{}
		hasPlanned, hasExtension := false, false
		for _, name := range f.Methods {
			row := methodRow{ID: symbol(name), Name: name, Registration: "core", ResultDef: t.ResultDefs[name]}
			d, registered := descriptors[name]
			switch {
			case slices.Contains(t.PlannedMethods, name):
				// Landing a handler in another row must not automatically enable a feature.
				hasPlanned = true
				row.Registration = "planned"
			case !registered:
				return fmt.Errorf("%s: method %q not in the daemon registry", f.ID, name)
			case extension[name]:
				hasExtension = true
				row.Registration = "extension"
			}
			if registered && row.Registration != "planned" {
				row.Scope = d.Scope
				if !slices.Contains([]string{protocol.MethodScopeOperatorRead, protocol.MethodScopeOperatorSessionsRead, protocol.MethodScopeOperatorWrite, protocol.MethodScopeOperatorAdmin, protocol.MethodScopeOperatorApprovals, protocol.MethodScopeOperatorQuestions, protocol.MethodScopeOperatorPairing}, d.Scope) {
					return fmt.Errorf("%s: %q requires a non-static operator grant (%s)", f.ID, name, d.Scope)
				}
				scopes[d.Scope] = true
			}
			methodRows[name] = row
		}
		for _, name := range f.Events {
			row := eventRow{ID: symbol(name), Name: name, Registration: "core"}
			if slices.Contains(t.PlannedEvents, name) {
				row.Registration = "planned"
				hasPlanned = true
			} else if !slices.Contains(ws.AllPushEvents, name) {
				return fmt.Errorf("%s: event %q not in the daemon catalog", f.ID, name)
			}
			eventRows[name] = row
		}
		switch f.Status {
		case "baseline", "qualified":
			if hasPlanned || f.MinimumDaemonBuild == nil || !buildVersion.MatchString(*f.MinimumDaemonBuild) || len(f.Methods)+len(f.Events) == 0 || f.GrantPredicate != "operator" || (f.Status == "baseline" && (f.OfflineMode != "online" || hasExtension)) {
				return fmt.Errorf("%s: invalid enabled daemon feature", f.ID)
			}
			if f.Status == "baseline" && *f.MinimumDaemonBuild != t.PriorBaseline {
				return fmt.Errorf("%s: baseline build mismatch", f.ID)
			}
		case "planned", "unqualified", "local":
			if f.MinimumDaemonBuild != nil || (f.Status == "planned") != hasPlanned {
				return fmt.Errorf("%s: invalid disabled build gate", f.ID)
			}
		default:
			return fmt.Errorf("%s: unknown status %q", f.ID, f.Status)
		}
		f.AllScopes = sortedKeys(scopes)
	}
	if err := checkIDs(featureIDs); err != nil {
		return err
	}
	for _, name := range t.PlannedMethods {
		if _, ok := methodRows[name]; !ok {
			return fmt.Errorf("unused planned method %q", name)
		}
	}
	for _, name := range t.PlannedEvents {
		if _, ok := eventRows[name]; !ok {
			return fmt.Errorf("unused planned event %q", name)
		}
	}
	for name := range t.ResultDefs {
		if _, ok := methodRows[name]; !ok {
			return fmt.Errorf("unused result definition for %q", name)
		}
	}
	methodNames, eventNames := sortedKeys(methodRows), sortedKeys(eventRows)
	if err := checkIDs(methodNames); err != nil {
		return err
	}
	if err := checkIDs(eventNames); err != nil {
		return err
	}
	for _, name := range methodNames {
		t.Methods = append(t.Methods, methodRows[name])
	}
	for _, name := range eventNames {
		t.Events = append(t.Events, eventRows[name])
	}
	sort.Slice(t.Features, func(i, j int) bool { return t.Features[i].ID < t.Features[j].ID })
	return addSchemas(t, schema)
}

func checkIDs(ids []string) error {
	seen := map[string]string{}
	for _, id := range ids {
		if !identifier.MatchString(id) {
			return fmt.Errorf("invalid identifier %q", id)
		}
		key := strings.ToLower(symbol(id))
		if prev, ok := seen[key]; ok {
			return fmt.Errorf("identifier collision: %q and %q", prev, id)
		}
		seen[key] = id
	}
	return nil
}

// Prefixes in the templates avoid language keywords; keep the raw ID as wire value.
func symbol(id string) string { return strings.NewReplacer(".", "_", "-", "_").Replace(id) }
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Outputs returns all checked-in generated files keyed by repository-relative path.
func Outputs(root string) (map[string][]byte, error) {
	t, err := loadTables(root)
	if err != nil {
		return nil, err
	}
	files := map[string]string{
		"apps/linux/src/client/desktop-features.generated.h":          "c.tmpl",
		"apps/macos/Sources/MetiqKit/DesktopFeatures.generated.swift": "swift.tmpl",
		"apps/windows/Metiq.App/Gateway/DesktopFeatures.g.cs":         "cs.tmpl",
		desktopSchemaDir + "/desktop-feature-matrix.md":               "matrix.tmpl",
	}
	funcs := template.FuncMap{"q": strconv.Quote, "sq": swiftQuote, "id": symbol, "join": strings.Join,
		"build": func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		},
		"cell": func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ") },
	}
	out := make(map[string][]byte, len(files))
	for path, name := range files {
		templates, err := template.New(name).Funcs(funcs).ParseFS(desktopTemplates, "desktop_templates/"+name)
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		if err := templates.ExecuteTemplate(&b, name, t); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out[path] = b.Bytes()
	}
	return out, nil
}

func swiftQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u{%X}`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
