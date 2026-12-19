package main

import (
	"fmt"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/skills"
	"metiq/internal/store/state"
)

func applySkillInvocation(turn *agent.Turn, cfg state.ConfigDoc, agentID, workspace string) error {
	input := strings.TrimLeft(turn.UserText, " \t\r\n")
	if !strings.HasPrefix(input, "/") {
		return nil
	}
	catalog, err := skills.BuildSkillCatalog(cfg, agentID)
	if err != nil {
		return err
	}
	invocation, err := skills.ResolveInvocation(catalog, workspace, input)
	if err != nil || invocation == nil {
		return err
	}
	manifest := invocation.Skill.Manifest
	if manifest.AllowedTools != nil {
		turn.SkillTools = make(map[string]bool, len(manifest.AllowedTools))
		for _, name := range manifest.AllowedTools {
			turn.SkillTools[name] = true
		}
	}
	switch manifest.CommandDispatch {
	case "":
		turn.Context = joinPromptSections(turn.Context, manifest.Body)
	case "tool":
		if strings.TrimSpace(manifest.CommandTool) == "" || (manifest.CommandArgMode != "" && manifest.CommandArgMode != "raw") {
			return fmt.Errorf("invalid tool dispatch for skill %q", invocation.Skill.SkillKey)
		}
		turn.SkillCommand = &agent.ToolCall{ID: turn.TurnID + "-skill", Name: manifest.CommandTool, Args: map[string]any{"command": invocation.Arguments, "commandName": invocation.CommandName, "skillName": manifest.Name}}
	default:
		return fmt.Errorf("unsupported command dispatch for skill %q", invocation.Skill.SkillKey)
	}
	return nil
}

// Session pins are prompt-only; neither import nor activation invokes a
// dependency installer, registers tools, or grants their use.
func applySessionLibrarySkills(turn *agent.Turn, store *state.SessionStore, entry state.SessionEntry, cfg state.ConfigDoc, workspace string) error {
	if len(entry.SkillLibrarySelections) == 0 {
		return nil
	}
	if entry.SpawnedWorkspace != "" {
		workspace = entry.SpawnedWorkspace
	}
	selected, err := sessionSkillLibrary(store).LoadSelections(entry.SkillLibrarySelections)
	if err != nil {
		return fmt.Errorf("session skill revision unavailable: %w", err)
	}
	budget := 16000
	for _, sk := range selected {
		m := sk.Manifest
		if m.DisableModelInvocation != nil && *m.DisableModelInvocation {
			continue
		}
		if m.Paths != nil {
			parts := strings.Fields(turn.UserText)
			if len(parts) < 3 || parts[0] != "/"+sk.SkillKey || parts[1] != "--path" || !m.MatchesPaths(workspace, parts[2]) {
				continue
			}
		}
		// A managed dependency/requirement is not granted by pinning. Builds
		// without an eligible native manifest leave the skill out of the prompt.
		if !skills.LibraryPromptEligible(sk, cfg) {
			continue
		}
		if len(m.Body) > budget {
			continue
		}
		budget -= len(m.Body)
		turn.Context = joinPromptSections(turn.Context, "Attached skill "+sk.SkillKey+":\n"+m.Body)
		if m.AllowedTools != nil {
			if turn.SkillTools == nil {
				turn.SkillTools = make(map[string]bool, len(m.AllowedTools))
				for _, name := range m.AllowedTools {
					turn.SkillTools[name] = true
				}
			} else {
				turn.SkillTools = m.RestrictTools(turn.SkillTools)
			}
		}
	}
	return nil
}
