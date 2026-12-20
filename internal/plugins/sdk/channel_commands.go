package sdk

import "context"

// CommandRegistry exposes the host's slash commands to opt-in adapters.
type CommandRegistry interface {
	Registered() []string
	WatchCommands() (<-chan struct{}, func())
}

type commandRegistryKey struct{}

func WithCommandRegistry(ctx context.Context, registry CommandRegistry) context.Context {
	return context.WithValue(ctx, commandRegistryKey{}, registry)
}

func ChannelCommandRegistry(ctx context.Context) CommandRegistry {
	registry, _ := ctx.Value(commandRegistryKey{}).(CommandRegistry)
	return registry
}
