package agent

import "context"

type delegationToolsKey struct{}

// DelegationTools reports the tools present on the creator's effective executor.
// Unknown surfaces are not evidence of permission.
func DelegationTools(ctx context.Context) (map[string]bool, bool) {
	allowed, ok := ctx.Value(delegationToolsKey{}).(map[string]bool)
	return CloneAllowedToolIDs(allowed), ok
}

func withDelegationTools(ctx context.Context, exec ToolExecutor) context.Context {
	allowed := make(map[string]bool)
	for _, def := range ToolDefinitions(exec) {
		allowed[def.Name] = true
	}
	return context.WithValue(ctx, delegationToolsKey{}, allowed)
}
