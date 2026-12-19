// Package channels — extension registry for channel plugins.
//
// Channel plugins follow a two-phase registration model:
//
//	1. Each extension package registers a lightweight constructor via
//	   sdk.RegisterChannelConstructor in its init().  No plugin instances
//	   are created and no I/O occurs at this stage.
//	2. extensions.RegisterConfigured(cfg) reads the live config, finds
//	   matching constructors, and calls RegisterChannelPlugin(ctor()).
//	3. AccountRuntime.Start resolves each configured account (including
//	   secret refs) and calls plugin.Connect().
//	4. Messages from connected channels are forwarded to the DM bus via
//	   the onMessage callback.
//
// To exclude an extension from the binary, remove its blank import from
// the daemon main.go.

package channels

import (
	"context"
	"fmt"
	"sync"

	"metiq/internal/plugins/sdk"
	"metiq/internal/store/state"
)

// ─── Global plugin registry ───────────────────────────────────────────────────

var (
	pluginMu    sync.RWMutex
	pluginsByID = map[string]sdk.ChannelPlugin{}
	pluginOrder []string
)

// RegisterChannelPlugin adds a ChannelPlugin to the global registry.
// Called by extensions.RegisterConfigured for each configured channel kind.
// Panics if a plugin with the same ID has already been registered.
func RegisterChannelPlugin(p sdk.ChannelPlugin) {
	pluginMu.Lock()
	defer pluginMu.Unlock()
	if _, ok := pluginsByID[p.ID()]; ok {
		panic(fmt.Sprintf("channel plugin %q already registered", p.ID()))
	}
	pluginsByID[p.ID()] = p
	pluginOrder = append(pluginOrder, p.ID())
}

// ListChannelPlugins returns all registered channel plugins in registration order.
func ListChannelPlugins() []sdk.ChannelPlugin {
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	out := make([]sdk.ChannelPlugin, 0, len(pluginOrder))
	for _, id := range pluginOrder {
		out = append(out, pluginsByID[id])
	}
	return out
}

// GetChannelPlugin looks up a registered channel plugin by ID.
func GetChannelPlugin(id string) (sdk.ChannelPlugin, bool) {
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	p, ok := pluginsByID[id]
	return p, ok
}

// ─── Extension channel handles ────────────────────────────────────────────────

// ExtensionHandle adapts an sdk.ChannelHandle to the Channel interface.
type ExtensionHandle struct {
	handle sdk.ChannelHandle
	edits  bool
}

func (e *ExtensionHandle) ID() string   { return e.handle.ID() }
func (e *ExtensionHandle) Type() string { return "extension" }
func (e *ExtensionHandle) Send(ctx context.Context, text string) error {
	return e.handle.Send(ctx, text)
}
func (e *ExtensionHandle) Close() { e.handle.Close() }

// DraftDestination checks only the effective handle. Do not unwrap policy
// wrappers to recover otherwise inaccessible edit or receipt methods.
func (e *ExtensionHandle) DraftDestination(threadID string) (DraftDestination, bool) {
	shape, shapeOK := e.handle.(sdk.DraftTextHandle)
	editor, editOK := e.handle.(sdk.EditHandle)
	if !e.edits || !shapeOK || !editOK {
		return DraftDestination{}, false
	}
	limit := shape.DraftTextLimit(threadID)
	if limit <= 0 {
		return DraftDestination{}, false
	}
	destination := DraftDestination{Edit: editor.EditMessage, FinalRunes: limit}
	if threadID != "" {
		sender, ok := e.handle.(ThreadSendReceiptHandle)
		if !ok {
			return DraftDestination{}, false
		}
		destination.Send = func(ctx context.Context, text string) (DeliveryReceipt, error) {
			return sender.SendInThreadWithReceipt(ctx, threadID, text)
		}
	} else {
		sender, ok := e.handle.(SendReceiptHandle)
		if !ok {
			return DraftDestination{}, false
		}
		destination.Send = sender.SendWithReceipt
	}
	if deleter, ok := e.handle.(DeleteMessageHandle); ok {
		destination.Delete = deleter.DeleteMessage
	}
	return destination, true
}

// channelConfigToMap serialises a NostrChannelConfig to a plain map
// so it can be passed generically to channel plugins.
func channelConfigToMap(c state.NostrChannelConfig) map[string]any {
	m := map[string]any{
		"kind":    c.Kind,
		"enabled": c.Enabled,
	}
	if c.GroupAddress != "" {
		m["group_address"] = c.GroupAddress
	}
	if c.ChannelID != "" {
		m["channel_id"] = c.ChannelID
	}
	if len(c.Relays) > 0 {
		m["relays"] = c.Relays
	}
	if c.AgentID != "" {
		m["agent_id"] = c.AgentID
	}
	if len(c.Tags) > 0 {
		m["tags"] = c.Tags
	}
	// Merge extension-specific config on top (allows token, webhook_url, etc.)
	for k, v := range c.Config {
		m[k] = v
	}
	return m
}

// ExtraGatewayMethods collects all gateway methods contributed by registered
// channel plugins that implement ChannelPluginWithMethods.
func ExtraGatewayMethods() []sdk.GatewayMethod {
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	var methods []sdk.GatewayMethod
	for _, p := range pluginsByID {
		if wp, ok := p.(sdk.ChannelPluginWithMethods); ok {
			methods = append(methods, wp.GatewayMethods()...)
		}
	}
	return methods
}
