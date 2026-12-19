package skills

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// RestrictTools intersects an already-authorized tool set with the manifest.
func (m Manifest) RestrictTools(authorized map[string]bool) map[string]bool {
	if m.AllowedTools == nil {
		return authorized
	}
	out := map[string]bool{}
	for _, name := range m.AllowedTools {
		if authorized[name] {
			out[name] = true
		}
	}
	return out
}

// MatchesPaths is an activation predicate only and does not authorize IO.
func (m Manifest) MatchesPaths(workspace string, candidates ...string) bool {
	if m.Paths == nil {
		return true
	}
	if workspace == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return false
	}
	for _, candidate := range candidates {
		if !relativePattern(filepath.ToSlash(candidate)) || strings.ContainsAny(candidate, "*?[") {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(root, candidate))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, real)
		if err != nil || !relativePattern(filepath.ToSlash(rel)) {
			continue
		}
		for _, pattern := range m.Paths {
			if relativePattern(pattern) && matchSegments(strings.Split(pattern, "/"), strings.Split(filepath.ToSlash(rel), "/")) {
				return true
			}
		}
	}
	return false
}

func relativePattern(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\:\x00") && !path.IsAbs(p) && path.Clean(p) == p
}

func matchSegments(pattern, parts []string) bool {
	// Dynamic programming avoids backtracking on multiple recursive wildcards.
	matches := make([]bool, len(parts)+1)
	matches[0] = true
	for _, part := range pattern {
		if part == "**" {
			for i := 1; i < len(matches); i++ {
				matches[i] = matches[i] || matches[i-1]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			ok, _ := path.Match(part, parts[i-1])
			matches[i] = matches[i-1] && ok
		}
		matches[0] = false
	}
	return matches[len(parts)]
}

type Invocation struct {
	Skill       *Skill
	Arguments   string
	CommandName string
}

// ResolveInvocation recognizes explicit user slash commands, never model output.
// A scoped command takes --path <workspace-relative-path> before the raw args.
func ResolveInvocation(catalog *SkillCatalog, workspace, input string) (*Invocation, error) {
	if catalog == nil || !strings.HasPrefix(input, "/") {
		return nil, nil
	}
	word, rest := splitWord(input)
	for _, resolved := range catalog.Skills {
		if resolved == nil || resolved.Skill == nil || word != "/"+resolved.Skill.SkillKey {
			continue
		}
		s := resolved.Skill
		if !resolved.UserInvocable || !resolved.PromptEligible {
			return nil, fmt.Errorf("skill %s is not available for user invocation", s.SkillKey)
		}
		if s.Manifest.Paths != nil {
			flag, tail := splitWord(rest)
			candidate, args := splitWord(tail)
			if flag != "--path" || !s.Manifest.MatchesPaths(workspace, candidate) {
				return nil, fmt.Errorf("skill %s does not match the workspace path", s.SkillKey)
			}
			rest = args
		}
		return &Invocation{Skill: s, Arguments: rest, CommandName: strings.TrimPrefix(word, "/")}, nil
	}
	return nil, nil
}

func splitWord(s string) (string, string) {
	if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
		return s[:i], strings.TrimLeft(s[i:], " \t\r\n")
	}
	return s, ""
}
