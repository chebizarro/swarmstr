// Command paritygen regenerates the checked-in OpenClaw parity catalogs.
//
// It intentionally reads OpenClaw's TypeScript descriptor catalogs as text:
// the descriptors are simple static object arrays and no Node toolchain is
// required to refresh or verify the snapshots.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"metiq/internal/gateway/methods"
)

type descriptor struct {
	Name       string
	Advertised bool
}

type sourceMetadata struct {
	Project  string            `json:"project"`
	Revision string            `json:"revision"`
	Files    map[string]string `json:"files"`
}

type triageConfig struct {
	SchemaVersion     int               `json:"schema_version"`
	CategoryValues    []string          `json:"category_values"`
	Groups            []triageGroup     `json:"groups"`
	MethodEquivalents map[string]string `json:"method_equivalents"`
	MethodNotes       map[string]string `json:"method_notes"`
	MethodCategories  map[string]string `json:"method_categories"`
}

type triageGroup struct {
	ID         string   `json:"id"`
	Prefixes   []string `json:"prefixes"`
	Category   string   `json:"category"`
	Workstream string   `json:"workstream"`
	Rationale  string   `json:"rationale"`
}

type gatewaySnapshot struct {
	SchemaVersion int            `json:"schema_version"`
	Source        sourceMetadata `json:"source"`
	CapturedAt    string         `json:"captured_at"`
	Summary       gatewaySummary `json:"summary"`
	Entries       []gatewayEntry `json:"entries"`
}

type gatewaySummary struct {
	OpenClawDefinedCount int            `json:"openclaw_defined_count"`
	OpenClawMethodCount  int            `json:"openclaw_method_count"`
	HiddenMethodCount    int            `json:"hidden_method_count"`
	Implemented          int            `json:"implemented"`
	Partial              int            `json:"partial"`
	Missing              int            `json:"missing"`
	TriageCategoryCounts map[string]int `json:"triage_category_counts"`
}

type gatewayEntry struct {
	Method      string `json:"method"`
	Status      string `json:"status"`
	MetiqMethod string `json:"metiq_method,omitempty"`
	Notes       string `json:"notes"`
	Triage      string `json:"triage"`
	TriageGroup string `json:"triage_group"`
	Workstream  string `json:"workstream"`
}

type cliClassifications struct {
	SchemaVersion   int                          `json:"schema_version"`
	StatusValues    []string                     `json:"status_values"`
	Classifications map[string]cliClassification `json:"classifications"`
}

type cliClassification struct {
	Status       string `json:"status"`
	MetiqCommand string `json:"metiq_command,omitempty"`
	MetiqEntry   string `json:"metiq_entry,omitempty"`
	Rationale    string `json:"rationale,omitempty"`
}

type cliSnapshot struct {
	SchemaVersion int            `json:"schema_version"`
	GeneratedFor  string         `json:"generated_for"`
	Reference     sourceMetadata `json:"reference"`
	CapturedAt    string         `json:"captured_at"`
	StatusValues  []string       `json:"status_values"`
	Summary       cliSummary     `json:"summary"`
	Groups        []cliEntry     `json:"groups"`
}

type cliSummary struct {
	OpenClawCommandCount int            `json:"openclaw_command_count"`
	StatusCounts         map[string]int `json:"status_counts"`
}

type cliEntry struct {
	Name            string `json:"name"`
	ReferenceSource string `json:"reference_source"`
	Status          string `json:"status"`
	MetiqCommand    string `json:"metiq_command,omitempty"`
	MetiqEntry      string `json:"metiq_entry,omitempty"`
	Rationale       string `json:"rationale,omitempty"`
}

type coreDeviationDoc struct {
	AcceptedDeviations []map[string]string `json:"accepted_deviations"`
}

type coreDeviationFixture struct {
	Source                    string              `json:"source"`
	CapturedAt                string              `json:"captured_at"`
	AcceptedMissingMethods    []string            `json:"accepted_missing_methods"`
	AcceptedAdditionalMethods []string            `json:"accepted_additional_methods"`
	AcceptedDeviations        []map[string]string `json:"accepted_deviations"`
}

type outputFile struct {
	Path string
	Data []byte
}

func main() {
	var (
		openclawRoot = flag.String("openclaw-root", "", "path to an OpenClaw checkout")
		openclawRev  = flag.String("openclaw-rev", "HEAD", "OpenClaw commit or ref to read")
		repoRoot     = flag.String("repo-root", ".", "path to the swarmstr checkout")
		check        = flag.Bool("check", false, "verify generated files without writing")
		gatewayOnly  = flag.Bool("gateway-only", false, "refresh only gateway and core-method snapshots, preserving CLI parity")
	)
	flag.Parse()

	if strings.TrimSpace(*openclawRoot) == "" {
		fatal(errors.New("--openclaw-root is required (or use scripts/refresh-parity.sh)"))
	}

	files, err := generate(filepath.Clean(*repoRoot), filepath.Clean(*openclawRoot), *openclawRev, *gatewayOnly)
	if err != nil {
		fatal(err)
	}
	if *check {
		for _, file := range files {
			current, err := os.ReadFile(file.Path)
			if err != nil {
				fatal(err)
			}
			if !bytes.Equal(current, file.Data) {
				fatal(fmt.Errorf("%s is stale; run scripts/refresh-parity.sh", file.Path))
			}
		}
		return
	}
	if err := replaceOutputs(files); err != nil {
		fatal(err)
	}
}

func replaceOutputs(files []outputFile) error {
	staged := make([]string, 0, len(files))
	defer func() {
		for _, path := range staged {
			os.Remove(path)
		}
	}()
	for _, file := range files {
		f, err := os.CreateTemp(filepath.Dir(file.Path), ".paritygen-*")
		if err != nil {
			return err
		}
		staged = append(staged, f.Name())
		err = f.Chmod(0o644)
		if err == nil {
			_, err = f.Write(file.Data)
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	for i, file := range files {
		if err := os.Rename(staged[i], file.Path); err != nil {
			return err
		}
		fmt.Printf("updated %s\n", file.Path)
	}
	return nil
}

func generate(repoRoot, openclawRoot, rev string, gatewayOnly bool) ([]outputFile, error) {
	src, err := resolveSource(openclawRoot, rev)
	if err != nil {
		return nil, err
	}
	gatewayDescriptors, gatewaySource, err := src.gateway()
	if err != nil {
		return nil, err
	}
	var coreCLI, subCLI []descriptor
	var cliSource sourceMetadata
	if !gatewayOnly {
		coreCLI, subCLI, cliSource, err = src.cli()
		if err != nil {
			return nil, err
		}
	}
	capturedAt := src.date

	var triage triageConfig
	if err := readJSON(filepath.Join(repoRoot, "docs/parity/gateway-triage.json"), &triage); err != nil {
		return nil, err
	}
	gatewayPath := filepath.Join(repoRoot, "docs/parity/gateway-method-parity.json")
	extensions, err := preserveGatewayMetadata(gatewayPath, &triage)
	if err != nil {
		return nil, err
	}
	var cliClasses cliClassifications
	if !gatewayOnly {
		if err := readJSON(filepath.Join(repoRoot, "docs/parity/cli-classifications.json"), &cliClasses); err != nil {
			return nil, err
		}
	}
	var deviationDoc coreDeviationDoc
	if err := readJSON(filepath.Join(repoRoot, "docs/parity/core-deviations.json"), &deviationDoc); err != nil {
		return nil, err
	}

	gateway, implemented, err := buildGatewaySnapshot(gatewayDescriptors, gatewaySource, capturedAt, triage)
	if err != nil {
		return nil, err
	}
	var cli cliSnapshot
	if !gatewayOnly {
		cli, err = buildCLISnapshot(coreCLI, subCLI, cliSource, capturedAt, cliClasses)
		if err != nil {
			return nil, err
		}
	}

	var additional []string
	for _, method := range parityMethods() {
		if _, ok := implemented[method]; !ok {
			additional = append(additional, method)
		}
	}
	sort.Strings(additional)
	coreFixture := coreDeviationFixture{
		Source:                    "docs/parity/gateway-method-parity.json",
		CapturedAt:                capturedAt,
		AcceptedMissingMethods:    []string{},
		AcceptedAdditionalMethods: additional,
		AcceptedDeviations:        deviationDoc.AcceptedDeviations,
	}

	gatewayJSON, err := marshalGatewaySnapshot(gateway, extensions)
	if err != nil {
		return nil, err
	}
	coreJSON, err := marshalJSON(coreFixture)
	if err != nil {
		return nil, err
	}
	files := []outputFile{
		{Path: gatewayPath, Data: gatewayJSON},
		{Path: filepath.Join(repoRoot, "cmd/metiqd/testdata/parity/core_method_surface_deviations.json"), Data: coreJSON},
	}
	if !gatewayOnly {
		cliJSON, err := marshalJSON(cli)
		if err != nil {
			return nil, err
		}
		files = append(files, outputFile{Path: filepath.Join(repoRoot, "docs/parity/cli-parity.json"), Data: cliJSON})
	}
	return files, nil
}

func preserveGatewayMetadata(path string, triage *triageConfig) (json.RawMessage, error) {
	var previous struct {
		Entries         []gatewayEntry  `json:"entries"`
		MetiqExtensions json.RawMessage `json:"metiq_extensions"`
	}
	if err := readJSON(path, &previous); err != nil {
		return nil, fmt.Errorf("load existing gateway metadata: %w", err)
	}
	if triage.MethodNotes == nil {
		triage.MethodNotes = map[string]string{}
	}
	for _, entry := range previous.Entries {
		if entry.Notes == "" {
			continue
		}
		// gateway-triage.json is authoritative when it explicitly carries a
		// method note. Otherwise retain the hand-curated note from the checked-in
		// snapshot across a baseline refresh.
		if _, explicit := triage.MethodNotes[entry.Method]; !explicit {
			triage.MethodNotes[entry.Method] = entry.Notes
		}
	}
	return previous.MetiqExtensions, nil
}

func marshalGatewaySnapshot(gateway gatewaySnapshot, extensions json.RawMessage) ([]byte, error) {
	raw, err := marshalJSON(gateway)
	if err != nil || len(extensions) == 0 {
		return raw, err
	}
	// This curated section includes dispositions and notes the registry cannot
	// supply. Insert its validated JSON value without reformatting it.
	raw = bytes.TrimSuffix(raw, []byte("\n}\n"))
	raw = append(raw, ",\n  \"metiq_extensions\": "...)
	raw = append(raw, extensions...)
	return append(raw, "\n}\n"...), nil
}

// parityMethods mirrors the fully capable surface checked by the daemon parity
// verifier. It does not change which methods a running daemon advertises.
func parityMethods() []string {
	names := methods.SupportedMethods()
	names = methods.WithMeetingTranscriptMethods(names)
	names = methods.WithMemoryEditorMethods(names)
	names = methods.WithMemorySyncMethods(names)
	return methods.WithMemoryPairingMethods(names)
}

func buildGatewaySnapshot(descriptors []descriptor, source sourceMetadata, capturedAt string, triage triageConfig) (gatewaySnapshot, map[string]struct{}, error) {
	validCategories := stringSet(triage.CategoryValues)
	prefixRule := map[string]triageGroup{}
	for _, group := range triage.Groups {
		if group.ID == "" || group.Rationale == "" {
			return gatewaySnapshot{}, nil, errors.New("gateway triage groups require id and rationale")
		}
		if _, ok := validCategories[group.Category]; !ok {
			return gatewaySnapshot{}, nil, fmt.Errorf("unknown gateway triage category %q", group.Category)
		}
		for _, prefix := range group.Prefixes {
			if _, exists := prefixRule[prefix]; exists {
				return gatewaySnapshot{}, nil, fmt.Errorf("gateway triage prefix %q is classified more than once", prefix)
			}
			prefixRule[prefix] = group
		}
	}

	supported := stringSet(parityMethods())
	defined := make(map[string]bool, len(descriptors))
	for _, descriptor := range descriptors {
		defined[descriptor.Name] = true
	}
	for method, category := range triage.MethodCategories {
		if !defined[method] {
			return gatewaySnapshot{}, nil, fmt.Errorf("stale gateway triage override for %q", method)
		}
		if _, ok := validCategories[category]; !ok || category == "implemented-native-equivalent" {
			return gatewaySnapshot{}, nil, fmt.Errorf("invalid gateway triage override %q for %q", category, method)
		}
		if strings.TrimSpace(triage.MethodNotes[method]) == "" {
			return gatewaySnapshot{}, nil, fmt.Errorf("gateway triage override for %q requires a method note", method)
		}
		if _, advertised := supported[method]; advertised && (category == "defer" || category == "accepted-deviation") {
			return gatewaySnapshot{}, nil, fmt.Errorf("gateway triage override %q is advertised by Metiq", method)
		}
	}
	usedPrefixes := map[string]struct{}{}
	implemented := map[string]struct{}{}
	summary := gatewaySummary{
		OpenClawDefinedCount: len(descriptors),
		Partial:              0,
		TriageCategoryCounts: map[string]int{},
	}
	var entries []gatewayEntry
	for _, descriptor := range descriptors {
		if !descriptor.Advertised {
			summary.HiddenMethodCount++
			continue
		}
		summary.OpenClawMethodCount++
		prefix := strings.SplitN(descriptor.Name, ".", 2)[0]
		group, ok := prefixRule[prefix]
		if !ok {
			return gatewaySnapshot{}, nil, fmt.Errorf("advertised gateway method %q has no triage group", descriptor.Name)
		}
		usedPrefixes[prefix] = struct{}{}
		status := "missing"
		metiqMethod := ""
		triageCategory := group.Category
		if category := triage.MethodCategories[descriptor.Name]; category != "" {
			triageCategory = category
		}
		if _, ok := supported[descriptor.Name]; ok {
			status = "implemented"
			metiqMethod = descriptor.Name
			implemented[descriptor.Name] = struct{}{}
			summary.Implemented++
		} else if nativeMethod := strings.TrimSpace(triage.MethodEquivalents[descriptor.Name]); nativeMethod != "" {
			if _, ok := supported[nativeMethod]; !ok {
				return gatewaySnapshot{}, nil, fmt.Errorf("gateway native equivalent %q -> %q is not supported", descriptor.Name, nativeMethod)
			}
			status = "implemented"
			metiqMethod = nativeMethod
			triageCategory = "implemented-native-equivalent"
			implemented[nativeMethod] = struct{}{}
			summary.Implemented++
		} else {
			summary.Missing++
		}
		if _, ok := validCategories[triageCategory]; !ok {
			return gatewaySnapshot{}, nil, fmt.Errorf("unknown gateway triage category %q", triageCategory)
		}
		summary.TriageCategoryCounts[triageCategory]++
		entries = append(entries, gatewayEntry{
			Method: descriptor.Name, Status: status, MetiqMethod: metiqMethod,
			Notes: triage.MethodNotes[descriptor.Name], Triage: triageCategory,
			TriageGroup: group.ID, Workstream: group.Workstream,
		})
	}
	for prefix := range prefixRule {
		if _, ok := usedPrefixes[prefix]; !ok {
			return gatewaySnapshot{}, nil, fmt.Errorf("stale gateway triage prefix %q matches no advertised method", prefix)
		}
	}
	return gatewaySnapshot{
		SchemaVersion: 2,
		Source:        source,
		CapturedAt:    capturedAt,
		Summary:       summary,
		Entries:       entries,
	}, implemented, nil
}

func buildCLISnapshot(core, sub []descriptor, source sourceMetadata, capturedAt string, cfg cliClassifications) (cliSnapshot, error) {
	validStatuses := stringSet(cfg.StatusValues)
	seen := map[string]struct{}{}
	statusCounts := map[string]int{}
	entries := make([]cliEntry, 0, len(core)+len(sub))
	add := func(descriptors []descriptor, referenceSource string) error {
		for _, descriptor := range descriptors {
			if _, ok := seen[descriptor.Name]; ok {
				return fmt.Errorf("duplicate CLI descriptor %q", descriptor.Name)
			}
			seen[descriptor.Name] = struct{}{}
			classification, ok := cfg.Classifications[descriptor.Name]
			if !ok {
				return fmt.Errorf("CLI descriptor %q has no classification", descriptor.Name)
			}
			if _, ok := validStatuses[classification.Status]; !ok {
				return fmt.Errorf("CLI descriptor %q has invalid status %q", descriptor.Name, classification.Status)
			}
			if classification.Status != "implemented" && classification.Rationale == "" {
				return fmt.Errorf("CLI descriptor %q requires a rationale for status %q", descriptor.Name, classification.Status)
			}
			statusCounts[classification.Status]++
			entries = append(entries, cliEntry{
				Name:            descriptor.Name,
				ReferenceSource: referenceSource,
				Status:          classification.Status,
				MetiqCommand:    classification.MetiqCommand,
				MetiqEntry:      classification.MetiqEntry,
				Rationale:       classification.Rationale,
			})
		}
		return nil
	}
	if err := add(core, "core"); err != nil {
		return cliSnapshot{}, err
	}
	if err := add(sub, "subcli"); err != nil {
		return cliSnapshot{}, err
	}
	for name := range cfg.Classifications {
		if _, ok := seen[name]; !ok {
			return cliSnapshot{}, fmt.Errorf("stale CLI classification %q matches no descriptor", name)
		}
	}
	return cliSnapshot{
		SchemaVersion: 2,
		GeneratedFor:  "metiq CLI parity",
		Reference:     source,
		CapturedAt:    capturedAt,
		StatusValues:  cfg.StatusValues,
		Summary: cliSummary{
			OpenClawCommandCount: len(entries),
			StatusCounts:         statusCounts,
		},
		Groups: entries,
	}, nil
}

func readJSON(path string, out any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func marshalJSON(value any) ([]byte, error) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func stringSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		out[item] = struct{}{}
	}
	return out
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "paritygen:", err)
	os.Exit(1)
}
