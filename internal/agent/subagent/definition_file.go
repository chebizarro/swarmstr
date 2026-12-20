package subagent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var definitionName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type FileDefinition struct {
	Tools           *[]string `yaml:"tools"`
	TimeoutMS       int       `yaml:"timeout_ms"`
	MaxOutputTokens int       `yaml:"max_output_tokens"`
	Prompt          string    `yaml:"-"`
}

// LoadFileDefinition reads only bounded, trusted workspace agent definitions.
func LoadFileDefinition(workspace, name string) (FileDefinition, error) {
	var def FileDefinition
	if workspace == "" || !definitionName.MatchString(name) {
		return def, errors.New("invalid workspace agent definition name")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return def, err
	}
	defer root.Close()
	defs, err := root.OpenRoot("agents")
	if err != nil {
		return def, err
	}
	defer defs.Close()
	info, err := defs.Stat(name + ".md")
	if err != nil {
		return def, err
	}
	if !info.Mode().IsRegular() {
		return def, errors.New("agent definition must be a regular file")
	}
	f, err := defs.Open(name + ".md")
	if err != nil {
		return def, err
	}
	defer f.Close()
	const maxSize = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return def, err
	}
	if len(raw) > maxSize {
		return def, errors.New("agent definition exceeds 64 KiB")
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if header, found := strings.CutPrefix(text, "---\n"); found {
		meta, body, ok := strings.Cut(header, "\n---\n")
		if !ok {
			return def, errors.New("unterminated agent definition front matter")
		}
		dec := yaml.NewDecoder(bytes.NewBufferString(meta))
		dec.KnownFields(true)
		if err := dec.Decode(&def); err != nil && err != io.EOF {
			return def, fmt.Errorf("invalid agent definition: %w", err)
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return def, errors.New("agent definition must contain one metadata document")
		}
		text = body
	}
	if def.TimeoutMS < 0 || def.TimeoutMS > 300000 || def.MaxOutputTokens < 0 || def.MaxOutputTokens > 4096 {
		return def, errors.New("invalid agent definition budget")
	}
	if def.Tools != nil {
		for _, name := range *def.Tools {
			if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "*? \\ \t\r\n") {
				return def, errors.New("agent definition tools must be exact names")
			}
		}
	}
	def.Prompt = strings.TrimSpace(text)
	if def.Prompt == "" {
		return def, errors.New("agent definition needs a prompt")
	}
	return def, nil
}
