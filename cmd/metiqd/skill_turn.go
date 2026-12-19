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
