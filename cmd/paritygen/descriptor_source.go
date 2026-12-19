package main

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

const (
	gatewayDescriptorPath = "src/gateway/methods/core-descriptors.ts"
	gatewayAppendedPath   = "src/gateway/methods/core-descriptors.appended.ts"
	gatewayOptionsPath    = "src/gateway/methods/core-descriptor-options.ts"
	coreCLIDescriptorPath = "src/cli/program/core-command-descriptors.ts"
	subCLIDescriptorPath  = "src/cli/program/subcli-descriptors.ts"
	subCLIMetadataPath    = "src/cli/program/subcli-command-metadata.ts"
	cliGroupPath          = "src/cli/program/command-group-descriptors.ts"
	appended              = "CORE_GATEWAY_METHOD_SPECS_APPENDED"
)

type descriptorSource struct {
	root, revision, date string
	paths                map[string]struct{}
}

func gitOutput(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	raw, err := cmd.Output()
	if err != nil {
		if status, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(status.Stderr)), err)
		}
		return nil, err
	}
	return raw, nil
}

func resolveSource(root, rev string) (descriptorSource, error) {
	raw, err := gitOutput(root, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return descriptorSource{}, err
	}
	sha := strings.TrimSpace(string(raw))
	date, err := gitOutput(root, "show", "-s", "--format=%cs", sha)
	if err != nil {
		return descriptorSource{}, err
	}
	tree, err := gitOutput(root, "ls-tree", "-r", "-z", "--name-only", sha, "--", "src/cli", "src/gateway/methods")
	if err != nil {
		return descriptorSource{}, err
	}
	return descriptorSource{root, sha, strings.TrimSpace(string(date)), stringSet(strings.Split(string(tree), "\x00"))}, nil
}

func (s descriptorSource) metadata() sourceMetadata {
	return sourceMetadata{Project: "openclaw", Revision: s.revision, Files: map[string]string{}}
}

func (s descriptorSource) read(path string, meta sourceMetadata) ([]string, error) {
	raw, err := gitOutput(s.root, "cat-file", "blob", s.revision+":"+path)
	if err != nil {
		return nil, err
	}
	meta.Files[path] = sha256Hex(raw)
	tokens, err := scan(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return tokens, nil
}

func (s descriptorSource) gateway() ([]descriptor, sourceMetadata, error) {
	meta := s.metadata()
	main, err := s.read(gatewayDescriptorPath, meta)
	if err != nil {
		return nil, meta, err
	}
	var extra [][]string
	if _, ok := s.paths[gatewayAppendedPath]; ok {
		tokens, err := s.read(gatewayAppendedPath, meta)
		if err != nil {
			return nil, meta, err
		}
		extra, err = declarationRows(tokens, appended)
		if err != nil {
			return nil, meta, err
		}
	}
	var options []string
	if _, ok := s.paths[gatewayOptionsPath]; ok {
		options, err = s.read(gatewayOptionsPath, meta)
		if err != nil {
			return nil, meta, err
		}
	}
	rows, err := declarationRows(main, "CORE_GATEWAY_METHOD_SPECS")
	if err != nil {
		return nil, meta, err
	}
	var expanded [][]string
	for _, row := range rows {
		if slices.Equal(row, []string{"...", appended}) && len(extra) != 0 {
			expanded = append(expanded, extra...)
			extra = nil
		} else {
			expanded = append(expanded, row)
		}
	}
	if len(extra) != 0 {
		return nil, meta, fmt.Errorf("unused %s declaration", appended)
	}
	out, err := projectRows(expanded, true, options)
	return out, meta, err
}

func (s descriptorSource) cli() ([]descriptor, []descriptor, sourceMetadata, error) {
	meta := s.metadata()
	core, err := s.read(coreCLIDescriptorPath, meta)
	if err != nil {
		return nil, nil, meta, err
	}
	legacy := len(declarations(core, "const", "coreCliCommandCatalog")) != 0
	moved := len(declarations(core, "const", "CORE_CLI_COMMAND_DESCRIPTORS")) != 0
	if legacy == moved {
		return nil, nil, meta, fmt.Errorf("expected exactly one known core CLI layout")
	}
	coreName, subName, subPath := "coreCliCommandCatalog", "subCliCommandCatalog", subCLIDescriptorPath
	if moved {
		coreName, subName, subPath = "CORE_CLI_COMMAND_DESCRIPTORS", "commands", subCLIMetadataPath
		// These declarations are types or path policies, not command rows.
		for _, input := range []struct{ path, kind, name string }{
			{cliGroupPath, "type", "NamedCommandDescriptor"},
			{"src/cli/command-catalog.ts", "const", "cliCommandCatalog"},
			{"src/cli/command-catalog-types.ts", "type", "CliCommandCatalogEntry"},
			{"src/cli/command-path-policy.ts", "function", "resolveCliCommandPathPolicy"},
			{"src/cli/command-registration-policy.ts", "function", "shouldEagerRegisterSubcommands"},
			{"src/cli/command-startup-policy.ts", "function", "resolveCliStartupPolicy"},
		} {
			tokens, err := s.read(input.path, meta)
			if err != nil {
				return nil, nil, meta, err
			}
			if len(declarations(tokens, input.kind, input.name)) != 1 {
				return nil, nil, meta, fmt.Errorf("%s: expected %s %s", input.path, input.kind, input.name)
			}
		}
		if _, ok := s.paths["src/cli/command-catalog-policies.ts"]; ok {
			return nil, nil, meta, fmt.Errorf("unexpected command-catalog-policies.ts in moved CLI layout")
		}
	}
	sub, err := s.read(subPath, meta)
	if err != nil {
		return nil, nil, meta, err
	}
	if moved {
		if _, ok := s.paths[subCLIDescriptorPath]; ok {
			legacySub, err := s.read(subCLIDescriptorPath, meta)
			if err != nil {
				return nil, nil, meta, err
			}
			if len(declarations(legacySub, "const", "subCliCommandCatalog")) != 0 {
				return nil, nil, meta, fmt.Errorf("ambiguous sub-CLI layout")
			}
		}
		for _, input := range []struct {
			tokens []string
			fields []string
		}{
			{core, strings.Fields("{ name , description , hasSubcommands , ... options }")},
			{sub, strings.Fields("{ name , description , hasSubcommands : true , ... options }")},
		} {
			at := declarations(input.tokens, "function", "command")
			if len(at) != 1 || !containsSequence(input.tokens[at[0]:], append([]string{"return"}, input.fields...)) {
				return nil, nil, meta, fmt.Errorf("unsupported CLI command helper")
			}
		}
	} else if _, ok := s.paths[subCLIMetadataPath]; ok {
		return nil, nil, meta, fmt.Errorf("unexpected sub-CLI metadata in legacy CLI layout")
	}
	coreRows, err := declarationRows(core, coreName)
	if err != nil {
		return nil, nil, meta, err
	}
	subRows, err := declarationRows(sub, subName)
	if err != nil {
		return nil, nil, meta, err
	}
	coreOut, err := projectRows(coreRows, false, nil)
	if err != nil {
		return nil, nil, meta, err
	}
	subOut, err := projectRows(subRows, false, nil)
	return coreOut, subOut, meta, err
}

func containsSequence(tokens, sequence []string) bool {
	for i := 0; i+len(sequence) <= len(tokens); i++ {
		if slices.Equal(tokens[i:i+len(sequence)], sequence) {
			return true
		}
	}
	return false
}

// scan tokenizes the descriptor subset, keeping quoted text opaque. It does not
// evaluate TypeScript. The input and nesting bounds also apply to malformed files.
func scan(raw []byte) ([]string, error) {
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("descriptor source exceeds 1 MiB")
	}
	s := string(raw)
	var tokens []string
	word := func(c byte) bool {
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '$'
	}
	for i := 0; i < len(s); {
		switch {
		case strings.ContainsRune(" \r\n\t", rune(s[i])):
			i++
		case strings.HasPrefix(s[i:], "//"):
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return tokens, nil
			}
			i += end
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("unterminated comment")
			}
			i += end + 4
		case strings.ContainsRune("\"'`", rune(s[i])):
			start, quote := i, s[i]
			i++
			for i < len(s) && s[i] != quote {
				if quote == '`' && strings.HasPrefix(s[i:], "${") {
					// Only the pinned policy's identifier interpolations are
					// opaque. Nested template expressions are unsupported.
					end := strings.IndexByte(s[i+2:], '}')
					if end < 1 || !safeName(s[i+2:i+2+end]) {
						return nil, fmt.Errorf("unsupported template interpolation")
					}
					i += end + 3
					continue
				}
				if s[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated string")
			}
			i++
			tokens = append(tokens, s[start:i])
		case word(s[i]):
			start := i
			for i < len(s) && word(s[i]) {
				i++
			}
			tokens = append(tokens, s[start:i])
		case strings.HasPrefix(s[i:], "..."), strings.HasPrefix(s[i:], "=>"):
			n := 2
			if s[i] == '.' {
				n = 3
			}
			tokens = append(tokens, s[i:i+n])
			i += n
		default:
			tokens = append(tokens, s[i:i+1])
			i++
		}
	}
	return tokens, nil
}

func declarations(tokens []string, kind, name string) []int {
	var out []int
	depth := 0
	for i, token := range tokens {
		if i+1 < len(tokens) && depth == 0 && token == kind && tokens[i+1] == name {
			out = append(out, i+2)
		}
		switch token {
		case "[", "{", "(":
			depth++
		case "]", "}", ")":
			depth--
		}
	}
	return out
}

func literal(tokens []string) (parts [][]string, used int, err error) {
	if len(tokens) == 0 {
		return nil, 0, fmt.Errorf("missing literal")
	}
	closeFor := map[string]string{"[": "]", "{": "}", "(": ")"}
	close := closeFor[tokens[0]]
	if close == "" {
		return nil, 0, fmt.Errorf("expected static literal, got %q", tokens[0])
	}
	stack := []string{close}
	start := 1
	for i := 1; i < len(tokens); i++ {
		token := tokens[i]
		switch {
		case closeFor[token] != "":
			if len(stack) == 64 {
				return nil, 0, fmt.Errorf("descriptor nesting exceeds 64")
			}
			stack = append(stack, closeFor[token])
		case token == "]" || token == "}" || token == ")":
			if token != stack[len(stack)-1] {
				return nil, 0, fmt.Errorf("unbalanced descriptor")
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				if i != start {
					parts = append(parts, tokens[start:i])
				}
				return parts, i + 1, nil
			}
		case token == "," && len(stack) == 1:
			if i == start {
				return nil, 0, fmt.Errorf("empty descriptor field")
			}
			parts = append(parts, tokens[start:i])
			start = i + 1
		}
	}
	return nil, 0, fmt.Errorf("unterminated descriptor literal")
}

func initializer(tokens []string, name string) ([]string, error) {
	at := declarations(tokens, "const", name)
	if len(at) != 1 {
		return nil, fmt.Errorf("expected one const %s; found %d", name, len(at))
	}
	for i := at[0]; i < len(tokens) && i-at[0] < 32; i++ {
		switch tokens[i] {
		case "=":
			return tokens[i+1:], nil
		case ";", "const":
			return nil, fmt.Errorf("missing initializer for %s", name)
		}
	}
	return nil, fmt.Errorf("unsupported declaration for %s", name)
}

func declarationRows(tokens []string, name string) ([][]string, error) {
	value, err := initializer(tokens, name)
	if err != nil {
		return nil, err
	}
	wrapped := len(value) >= 2 && slices.Equal(value[:2], []string{"defineCommandDescriptorCatalog", "("})
	if wrapped {
		value = value[2:]
	}
	if len(value) == 0 || value[0] != "[" {
		return nil, fmt.Errorf("%s: expected static array", name)
	}
	rows, used, err := literal(value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	tail := value[used:]
	if len(tail) >= 2 && slices.Equal(tail[:2], []string{"as", "const"}) {
		tail = tail[2:]
	}
	constraint := strings.Fields("satisfies readonly CoreGatewayMethodSpecRow [ ]")
	if len(tail) >= len(constraint) && slices.Equal(tail[:len(constraint)], constraint) {
		tail = tail[len(constraint):]
	}
	if wrapped && len(tail) > 0 && tail[0] == ")" {
		tail = tail[1:]
	} else if wrapped {
		return nil, fmt.Errorf("%s: unsupported catalog wrapper", name)
	}
	if len(rows) == 0 || len(tail) == 0 || tail[0] != ";" {
		return nil, fmt.Errorf("%s: empty or non-static array declaration", name)
	}
	return rows, nil
}

func stringToken(tokens []string) (string, bool) {
	if len(tokens) != 1 || len(tokens[0]) < 2 || (tokens[0][0] != '"' && tokens[0][0] != '\'') {
		return "", false
	}
	return tokens[0][1 : len(tokens[0])-1], true
}

func safeName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._", c) {
			return false
		}
	}
	return true
}

// advertise projects literal policy objects and statically resolves their
// constant spreads, in source order. Other policy values do not affect it.
func advertise(value, options []string, depth int) (flag string, err error) {
	if depth > 16 || len(value) == 0 {
		return "", fmt.Errorf("invalid advertise policy")
	}
	if len(value) == 1 && safeName(value[0]) {
		init, err := initializer(options, value[0])
		if err != nil {
			return "", err
		}
		_, used, err := literal(init)
		if err != nil {
			return "", err
		}
		if len(init) < used+3 || !slices.Equal(init[used:used+3], []string{"as", "const", ";"}) {
			return "", fmt.Errorf("non-static policy %s", value[0])
		}
		return advertise(init[:used], options, depth+1)
	}
	if value[0] != "{" {
		return "", fmt.Errorf("expected static policy object")
	}
	fields, used, err := literal(value)
	if err != nil || used != len(value) {
		return "", fmt.Errorf("invalid policy object: %v", value)
	}
	for _, field := range fields {
		if len(field) == 2 && field[0] == "..." {
			inherited, err := advertise(field[1:], options, depth+1)
			if err != nil {
				return "", err
			}
			if inherited != "" {
				flag = inherited
			}
			continue
		}
		if len(field) < 3 || field[1] != ":" {
			return "", fmt.Errorf("unsupported policy field: %v", field)
		}
		key := field[0]
		if quoted, ok := stringToken(field[:1]); ok {
			key = quoted
		}
		if !safeName(key) {
			return "", fmt.Errorf("unsupported policy key: %s", key)
		}
		if key == "advertise" {
			if len(field) != 3 || field[2] != "false" && field[2] != "true" {
				return "", fmt.Errorf("non-boolean advertise field")
			}
			flag = field[2]
		}
	}
	return flag, nil
}

func projectRows(rows [][]string, gateway bool, options []string) ([]descriptor, error) {
	seen := map[string]struct{}{}
	out := make([]descriptor, 0, len(rows))
	for _, row := range rows {
		var name string
		flag := ""
		call := !gateway && row[0] == "command"
		if call {
			row = row[1:]
		}
		fields, used, err := literal(row)
		if err != nil || used != len(row) {
			return nil, fmt.Errorf("unsupported descriptor row: %v", row)
		}
		switch row[0] {
		case "[":
			if !gateway || len(fields) < 4 || len(fields) > 5 {
				return nil, fmt.Errorf("invalid gateway tuple: %v", row)
			}
			name, _ = stringToken(fields[0])
			for i := 1; i < 4; i++ {
				if _, ok := stringToken(fields[i]); !ok && !(i == 1 && slices.Equal(fields[i], []string{"null"})) {
					return nil, fmt.Errorf("%s: non-static tuple slot %d", name, i)
				}
			}
			if len(fields) == 5 {
				flag, err = advertise(fields[4], options, 0)
			}
		case "(":
			if !call || len(fields) < 2 || len(fields) > 4 {
				return nil, fmt.Errorf("invalid CLI command call")
			}
			name, _ = stringToken(fields[0])
			for _, field := range fields[1:] {
				if slices.Contains(field, "...") {
					return nil, fmt.Errorf("%s: dynamic command options", name)
				}
				if field[0] == "{" {
					props, _, err := literal(field)
					if err != nil {
						return nil, err
					}
					for _, prop := range props {
						quoted, _ := stringToken(prop[:1])
						if prop[0] == "name" || quoted == "name" {
							return nil, fmt.Errorf("%s: command options override name", name)
						}
					}
					if _, err := advertise(field, nil, 0); err != nil {
						return nil, err
					}
				} else if len(field) != 1 {
					return nil, fmt.Errorf("%s: unsupported command argument", name)
				}
			}
		case "{":
			for _, field := range fields {
				if len(field) < 3 || field[1] != ":" {
					return nil, fmt.Errorf("unsupported descriptor field: %v", field)
				}
				key := field[0]
				if quoted, ok := stringToken(field[:1]); ok {
					key = quoted
				}
				if !safeName(key) {
					return nil, fmt.Errorf("unsupported descriptor key: %s", key)
				}
				if key == "name" {
					if name != "" {
						return nil, fmt.Errorf("duplicate name field")
					}
					name, _ = stringToken(field[2:])
					if !safeName(name) {
						return nil, fmt.Errorf("non-literal descriptor name")
					}
				}
			}
			if gateway {
				flag, err = advertise(row, options, 0)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !safeName(name) {
			return nil, fmt.Errorf("missing or unsupported descriptor name: %v", row)
		}
		if _, ok := seen[name]; ok {
			return nil, fmt.Errorf("duplicate descriptor %q", name)
		}
		seen[name] = struct{}{}
		out = append(out, descriptor{Name: name, Advertised: flag != "false"})
	}
	return out, nil
}

func parseDescriptorArray(raw []byte, marker string, gateway bool) ([]descriptor, error) {
	tokens, err := scan(raw)
	if err != nil {
		return nil, err
	}
	rows, err := declarationRows(tokens, strings.TrimPrefix(marker, "const "))
	if err != nil {
		return nil, err
	}
	return projectRows(rows, gateway, nil)
}
