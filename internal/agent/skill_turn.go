package agent

import (
	"context"
	"fmt"
)

func narrowSkillTurn(turn *Turn) {
	defs := make([]ToolDefinition, 0, len(turn.Tools))
	allowed := make(map[string]bool)
	for _, def := range turn.Tools {
		if turn.SkillTools[def.Name] {
			defs = append(defs, def)
			allowed[def.Name] = true
		}
	}
	turn.Tools = defs
	turn.Executor = FilteredToolExecutor(turn.Executor, allowed)
}

func (r *ProviderRuntime) runSkillCommand(ctx context.Context, turn Turn, onChunk func(string)) (TurnResult, error) {
	call := *turn.SkillCommand
	for _, def := range turn.Tools {
		if def.Name != call.Name || turn.Executor == nil {
			continue
		}
		result, err := r.buildResult(ctx, turn, ProviderResult{ToolCalls: []ToolCall{call}}, turn.Executor)
		if err == nil && onChunk != nil {
			onChunk(result.Text)
		}
		return result, err
	}
	return TurnResult{}, fmt.Errorf("skill command tool %q is not available in this session", call.Name)
}
