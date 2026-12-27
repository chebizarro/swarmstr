package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	jsonschema "github.com/google/jsonschema-go/jsonschema"
	"metiq/internal/agent/toolloop"
	policy "metiq/internal/policy/toolpolicy"
)

// ─── Tool definition types ────────────────────────────────────────────────────

// ToolDefinition describes a tool to the LLM provider via its native API.
// Providers (Anthropic, OpenAI, Gemini) use these to generate proper function-call
// responses rather than relying on system-prompt text alone.
type ToolDefinition struct {
	// Name is the unique tool identifier (snake_case, matches ToolRegistry key).
	Name string `json:"name"`
	// Description explains what the tool does. Good descriptions dramatically
	// improve how reliably the model chooses and parameterises the tool.
	Description string `json:"description"`
	// Parameters is the normalized JSON Schema object describing the tool's input.
	// Built-in tools generally use this path.
	Parameters ToolParameters `json:"input_schema,omitempty"`
	// InputJSONSchema preserves richer raw JSON Schema when the canonical source
	// defines it directly (matching src inputJSONSchema semantics for MCP/plugin tools).
	InputJSONSchema map[string]any `json:"-"`
	// ParamAliases maps commonly-hallucinated parameter names to their canonical
	// equivalents. Applied before JSON Schema validation so the model can use
	// shorthand names like "depth" instead of "max_depth" without triggering
	// additionalProperties errors. Not sent to the model.
	ParamAliases map[string]string `json:"-"`
}

// ToolParameters is a JSON Schema object for a tool's input.
type ToolParameters struct {
	Type       string                   `json:"type"`
	Properties map[string]ToolParamProp `json:"properties,omitempty"`
	Required   []string                 `json:"required,omitempty"`
}

// ToolParamProp describes a single parameter property.
type ToolParamProp struct {
	Type        string         `json:"type"`
	Description string         `json:"description,omitempty"`
	Enum        []string       `json:"enum,omitempty"`
	Items       *ToolParamProp `json:"items,omitempty"` // for array types
	Default     interface{}    `json:"default,omitempty"`
}

// ToolOriginKind identifies where a tool came from.
// Mirrors the provenance split used in the canonical src tool pool assembly.
type ToolOriginKind string

const (
	ToolOriginKindUnknown ToolOriginKind = "unknown"
	ToolOriginKindBuiltin ToolOriginKind = "builtin"
	ToolOriginKindPlugin  ToolOriginKind = "plugin"
	ToolOriginKindMCP     ToolOriginKind = "mcp"
	ToolOriginKindGRPC    ToolOriginKind = "grpc"
)

// ToolExposureMode lets external providers request a specific inline/deferred
// surface for a descriptor. Auto keeps the shared PartitionTools heuristics.
type ToolExposureMode string

const (
	ToolExposureModeAuto     ToolExposureMode = "auto"
	ToolExposureModeInline   ToolExposureMode = "inline"
	ToolExposureModeDeferred ToolExposureMode = "deferred"
)

// ToolInterruptBehavior describes what should happen when a new user message
// arrives while a tool is still running. The canonical src default is "block".
type ToolInterruptBehavior string

const (
	ToolInterruptBehaviorBlock  ToolInterruptBehavior = "block"
	ToolInterruptBehaviorCancel ToolInterruptBehavior = "cancel"
)

// ToolOrigin captures the descriptor provenance for a registered tool.
type ToolOrigin struct {
	Kind          ToolOriginKind `json:"kind,omitempty"`
	PluginID      string         `json:"plugin_id,omitempty"`
	ServerName    string         `json:"server_name,omitempty"`
	CanonicalName string         `json:"canonical_name,omitempty"`
}

// ToolTraits captures runtime traits ported from the canonical src Tool type.
// Defaults fail closed to match src/Tool.ts TOOL_DEFAULTS:
// concurrency safe=false, read only=false, destructive=false, interrupt=block.
type ToolTraits struct {
	// EndsTurn makes a successful invocation return its output as final text.
	EndsTurn          bool                  `json:"ends_turn,omitempty"`
	ConcurrencySafe   bool                  `json:"concurrency_safe,omitempty"`
	ReadOnly          bool                  `json:"read_only,omitempty"`
	Destructive       bool                  `json:"destructive,omitempty"`
	InterruptBehavior ToolInterruptBehavior `json:"interrupt_behavior,omitempty"`
}

// ToolDescriptor is the canonical metadata contract for registered tools.
// Provider-facing ToolDefinition values are projected from descriptors.
type ToolDescriptor struct {
	Name            string            `json:"name"`
	Description     string            `json:"description,omitempty"`
	Parameters      ToolParameters    `json:"input_schema,omitempty"`
	InputJSONSchema map[string]any    `json:"-"`
	ParamAliases    map[string]string `json:"-"`
	Origin          ToolOrigin        `json:"origin,omitempty"`
	Traits          ToolTraits        `json:"traits,omitempty"`
	Exposure        ToolExposureMode  `json:"exposure,omitempty"`
}

// Definition projects a provider-facing ToolDefinition from the canonical
// descriptor contract.
func (d ToolDescriptor) Definition() ToolDefinition {
	d = normalizeToolDescriptor(d.Name, d)
	return ToolDefinition{
		Name:            d.Name,
		Description:     d.Description,
		Parameters:      cloneToolParameters(d.Parameters),
		InputJSONSchema: cloneJSONMap(d.InputJSONSchema),
		ParamAliases:    cloneStringMap(d.ParamAliases),
	}
}

type ToolCall struct {
	ID   string         `json:"id,omitempty"` // provider-assigned call ID for tool_result linking
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type ToolTrace struct {
	FileReceipt *ToolFileReceipt `json:"-"`
	Call        ToolCall         `json:"call"`
	Result      string           `json:"result,omitempty"`
	Error       string           `json:"error,omitempty"`
	Descriptor  ToolDescriptor   `json:"-"`
}

type ToolExecutor interface {
	Execute(context.Context, ToolCall) (string, error)
}

type loopDetectionConfigProvider interface {
	LoopDetectionConfig() *toolloop.Config
}

type ToolFunc func(context.Context, map[string]any) (string, error)

// ToolSemanticValidator is the Go analogue of src validateInput. It runs after
// schema validation and before pre-execute hooks.
type ToolSemanticValidator func(ctx context.Context, call ToolCall, desc ToolDescriptor) error

// ToolTraitResolvers provide input-aware runtime trait resolution matching the
// canonical src callable trait methods.
type ToolTraitResolvers struct {
	IsConcurrencySafe func(args map[string]any) bool
	IsReadOnly        func(args map[string]any) bool
	IsDestructive     func(args map[string]any) bool
	InterruptBehavior func() ToolInterruptBehavior
}

// ToolRegistration is the additive registration surface for tools that need
// validators or runtime trait resolvers in addition to static descriptors.
type ToolRegistration struct {
	Func            ToolFunc
	Descriptor      ToolDescriptor
	ProviderVisible bool
	Validate        ToolSemanticValidator
	Traits          ToolTraitResolvers
}

// ToolExecutionPhase identifies which execution phase failed.
type ToolExecutionPhase string

const (
	ToolExecutionPhaseSchemaValidation   ToolExecutionPhase = "schema_validation"
	ToolExecutionPhaseSemanticValidation ToolExecutionPhase = "semantic_validation"
	ToolExecutionPhasePreExecute         ToolExecutionPhase = "pre_execute"
	ToolExecutionPhaseExecute            ToolExecutionPhase = "execute"
	ToolExecutionPhasePostExecute        ToolExecutionPhase = "post_execute"
)

// ToolExecutionError preserves which phase failed while keeping Execute's
// existing string,error contract unchanged.
type ToolExecutionError struct {
	ToolName string
	Phase    ToolExecutionPhase
	Cause    error
}

func (e *ToolExecutionError) Error() string {
	if e == nil || e.Cause == nil {
		return ""
	}
	return e.Cause.Error()
}

func (e *ToolExecutionError) Unwrap() error { return e.Cause }

// ToolPreExecuteHook runs after validation but before execution. It may reject
// the call or rewrite the ToolCall passed to the execute phase.
type ToolPreExecuteHook func(ctx context.Context, call ToolCall, desc ToolDescriptor) (ToolCall, error)

// ToolPostExecuteHook runs after successful execution and may rewrite the raw
// tool result before it is returned.
type ToolPostExecuteHook func(ctx context.Context, call ToolCall, desc ToolDescriptor, result string) (string, error)

// ToolExecuteErrorHook observes execute/post-execute failures and may replace
// the error returned to the caller.
type ToolExecuteErrorHook func(ctx context.Context, call ToolCall, desc ToolDescriptor, err error) error

// sessionIDKey is the context key for the current session ID.
type sessionIDKey struct{}

// runIDKey is the context key for the current gateway execution/run ID.
type runIDKey struct{}

// memoryScopeKey is the context key for the current scoped-memory contract.
type memoryScopeKey struct{}

// MemoryScopeContext carries the resolved worker/agent memory contract for the
// current turn. The canonical scope values come from src (`user|project|local`)
// while metiq supplies the concrete agent/workspace/session namespace.
type MemoryScopeContext struct {
	Scope        string
	AgentID      string
	WorkspaceDir string
	SessionID    string
}

// ContextWithSessionID returns a child context carrying the session ID.
func ContextWithSessionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionIDKey{}, id)
}

// ContextWithRunID returns a child context carrying the gateway run ID.
func ContextWithRunID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, runIDKey{}, id)
}

// ContextWithMemoryScope returns a child context carrying the resolved
// memory-scope contract for the current turn.
func ContextWithMemoryScope(ctx context.Context, scope MemoryScopeContext) context.Context {
	return context.WithValue(ctx, memoryScopeKey{}, scope)
}

// SessionIDFromContext extracts the session ID injected by the runtime.
// Returns "" if no session ID is set.
func SessionIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(sessionIDKey{}).(string); ok {
		return v
	}
	return ""
}

// RunIDFromContext extracts the gateway run ID, if one was assigned.
func RunIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(runIDKey{}).(string); ok {
		return v
	}
	return ""
}

// MemoryScopeFromContext extracts the resolved worker/agent memory scope.
func MemoryScopeFromContext(ctx context.Context) MemoryScopeContext {
	if v, ok := ctx.Value(memoryScopeKey{}).(MemoryScopeContext); ok {
		return v
	}
	return MemoryScopeContext{}
}

// ResolveSessionID returns the explicit arg value if non-empty, otherwise
// falls back to the session ID from context.  Tools should prefer this over
// reading args["session_id"] directly — it lets the runtime provide the
// default while still allowing explicit cross-session overrides.
func ResolveSessionID(ctx context.Context, args map[string]any) string {
	if v := ArgString(args, "session_id"); v != "" {
		return v
	}
	return SessionIDFromContext(ctx)
}

// ResolveSessionIDStrict resolves session_id with strict type validation.
// If args includes session_id, it must be a string (empty string falls back
// to context). If args omits session_id, context value is used.
func ResolveSessionIDStrict(ctx context.Context, args map[string]any) (string, error) {
	if args != nil {
		if raw, exists := args["session_id"]; exists {
			s, ok := raw.(string)
			if !ok {
				return "", fmt.Errorf("session_id must be a string")
			}
			s = strings.TrimSpace(s)
			if s != "" {
				return s, nil
			}
		}
	}
	return SessionIDFromContext(ctx), nil
}

// ToolMiddleware is the legacy execute-phase wrapper. It now wraps only the raw
// execute phase, not schema validation or pre/post hooks.
type ToolMiddleware func(ctx context.Context, call ToolCall, next func(context.Context, ToolCall) (string, error)) (string, error)

type toolEntry struct {
	fn              ToolFunc
	descriptor      ToolDescriptor
	providerVisible bool
	validate        ToolSemanticValidator
	traits          ToolTraitResolvers
	schemaOnce      sync.Once
	resolvedSchema  *jsonschema.Resolved
	schemaErr       error
}

type ToolRegistry struct {
	mu           sync.RWMutex
	entries      map[string]*toolEntry
	middleware   ToolMiddleware
	preHooks     []ToolPreExecuteHook
	postHooks    []ToolPostExecuteHook
	errorHooks   []ToolExecuteErrorHook
	loopRegistry *toolloop.Registry
	loopConfig   *toolloop.Config
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{entries: map[string]*toolEntry{}}
}

// SetMiddleware installs a middleware that wraps the execute phase of every
// Execute call. Calling SetMiddleware again replaces the previous middleware.
// Pass nil to remove it.
func (r *ToolRegistry) SetMiddleware(mw ToolMiddleware) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.middleware = mw
}

// AddPreExecuteHook appends a pre-execute hook to the registry pipeline.
func (r *ToolRegistry) AddPreExecuteHook(h ToolPreExecuteHook) {
	if h != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.preHooks = append(r.preHooks, h)
	}
}

// AddPostExecuteHook appends a post-execute hook to the registry pipeline.
func (r *ToolRegistry) AddPostExecuteHook(h ToolPostExecuteHook) {
	if h != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.postHooks = append(r.postHooks, h)
	}
}

// AddExecuteErrorHook appends an execute-error hook to the registry pipeline.
func (r *ToolRegistry) AddExecuteErrorHook(h ToolExecuteErrorHook) {
	if h != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.errorHooks = append(r.errorHooks, h)
	}
}

// SetLoopDetection configures per-session loop detection for shared agentic loops.
// The config covers both pre-execution tool-call loop detection and
// assistant-text thrashing sensitivity used by the shared loop.
func (r *ToolRegistry) SetLoopDetection(registry *toolloop.Registry, cfg toolloop.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfgCopy := cfg
	r.loopRegistry = registry
	r.loopConfig = &cfgCopy
}

func (r *ToolRegistry) LoopDetectionConfig() *toolloop.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.loopConfig == nil {
		return nil
	}
	cfgCopy := *r.loopConfig
	return &cfgCopy
}

func (r *ToolRegistry) Register(name string, fn ToolFunc) {
	r.RegisterTool(name, ToolRegistration{
		Func: fn,
		Descriptor: ToolDescriptor{
			Name:   name,
			Origin: ToolOrigin{Kind: ToolOriginKindBuiltin},
		},
		ProviderVisible: false,
	})
}

// RegisterWithDef registers a tool alongside its ToolDefinition for provider-side
// native function-calling.  If def.Name is empty it is set to name.
func (r *ToolRegistry) RegisterWithDef(name string, fn ToolFunc, def ToolDefinition) {
	r.RegisterTool(name, ToolRegistration{
		Func:            fn,
		Descriptor:      descriptorFromDefinition(name, def),
		ProviderVisible: true,
	})
}

// RegisterWithDescriptor registers a tool alongside its canonical descriptor.
func (r *ToolRegistry) RegisterWithDescriptor(name string, fn ToolFunc, desc ToolDescriptor) {
	r.RegisterTool(name, ToolRegistration{
		Func:            fn,
		Descriptor:      desc,
		ProviderVisible: true,
	})
}

// RegisterTool is the canonical additive registration path for executable tools.
func (r *ToolRegistry) RegisterTool(name string, reg ToolRegistration) {
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entryForUpdateLocked(name)
	if reg.Func != nil {
		entry.fn = reg.Func
	}
	entry.descriptor = cloneToolDescriptor(normalizeToolDescriptor(name, reg.Descriptor))
	entry.providerVisible = entry.providerVisible || reg.ProviderVisible
	if reg.Validate != nil {
		entry.validate = reg.Validate
	}
	if hasTraitResolvers(reg.Traits) {
		entry.traits = reg.Traits
	}
	entry.resetSchemaCache()
}

// SetDefinition attaches or updates a ToolDefinition for an already-registered
// tool.  Useful when tools are registered via Register() and descriptions are
// added later.
func (r *ToolRegistry) SetDefinition(name string, def ToolDefinition) {
	r.SetDescriptor(name, descriptorFromDefinition(name, def))
}

// SetDescriptor attaches or updates a ToolDescriptor for an already-registered
// tool. Useful when execution and metadata are wired in separate phases.
func (r *ToolRegistry) SetDescriptor(name string, desc ToolDescriptor) {
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entryForUpdateLocked(name)
	entry.descriptor = cloneToolDescriptor(normalizeToolDescriptor(name, desc))
	entry.providerVisible = true
	entry.resetSchemaCache()
}

// Remove unregisters a tool from the registry.
func (r *ToolRegistry) Remove(name string) bool {
	if name == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[name]; !ok {
		return false
	}
	delete(r.entries, name)
	return true
}

// ProviderDescriptors returns the provider-visible canonical tool descriptors
// ordered through the shared tool-pool assembly path. This mirrors the
// canonical src built-in-prefix assembly semantics: built-ins stay as a
// contiguous, name-sorted prefix and non-builtins are sorted separately.
func (r *ToolRegistry) ProviderDescriptors() []ToolDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ToolDescriptor, 0, len(r.entries))
	for _, entry := range r.entries {
		if entry == nil || !entry.providerVisible {
			continue
		}
		out = append(out, cloneToolDescriptor(entry.descriptor))
	}
	return AssembleToolDescriptors(out, nil)
}

// Definitions returns the provider-visible ToolDefinitions, sorted by name for
// deterministic ordering.
func (r *ToolRegistry) Definitions() []ToolDefinition {
	return ToolDefinitionsFromDescriptors(r.ProviderDescriptors())
}

// Descriptor returns the canonical descriptor for a registered tool.
func (r *ToolRegistry) Descriptor(name string) (ToolDescriptor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[name]
	if !ok || entry == nil {
		return ToolDescriptor{}, false
	}
	return cloneToolDescriptor(entry.descriptor), true
}

// Descriptors returns all canonical tool descriptors sorted by name.
func (r *ToolRegistry) Descriptors() []ToolDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ToolDescriptor, 0, len(r.entries))
	for _, entry := range r.entries {
		if entry == nil {
			continue
		}
		out = append(out, cloneToolDescriptor(entry.descriptor))
	}
	return AssembleToolDescriptors(out, nil)
}

// AssembleToolDescriptors is the canonical Go tool-pool assembly helper. It
// ports the src/tools.ts ordering semantics onto normalized descriptors:
// built-ins remain a contiguous sorted prefix, non-builtins are sorted
// separately, and earlier partitions win on name conflict.
func AssembleToolDescriptors(descs []ToolDescriptor, allowed map[string]bool) []ToolDescriptor {
	if len(descs) == 0 {
		return nil
	}

	builtin := make([]ToolDescriptor, 0, len(descs))
	external := make([]ToolDescriptor, 0, len(descs))
	for _, desc := range descs {
		desc = normalizeToolDescriptor(desc.Name, desc)
		if desc.Name == "" {
			continue
		}
		if allowed != nil && !allowed[desc.Name] {
			continue
		}
		switch desc.Origin.Kind {
		case ToolOriginKindPlugin, ToolOriginKindMCP, ToolOriginKindGRPC:
			external = append(external, desc)
		default:
			builtin = append(builtin, desc)
		}
	}

	sort.Slice(builtin, func(i, j int) bool { return builtin[i].Name < builtin[j].Name })
	sort.Slice(external, func(i, j int) bool { return external[i].Name < external[j].Name })

	out := make([]ToolDescriptor, 0, len(builtin)+len(external))
	seen := make(map[string]struct{}, len(out))
	appendUnique := func(list []ToolDescriptor) {
		for _, desc := range list {
			if _, ok := seen[desc.Name]; ok {
				continue
			}
			seen[desc.Name] = struct{}{}
			out = append(out, desc)
		}
	}
	appendUnique(builtin)
	appendUnique(external)
	if len(out) == 0 {
		return nil
	}
	return out
}

// ToolDefinitionsFromDescriptors projects provider-visible definitions from an
// assembled descriptor list without re-sorting or re-deduplicating.
func ToolDefinitionsFromDescriptors(descs []ToolDescriptor) []ToolDefinition {
	if len(descs) == 0 {
		return nil
	}
	out := make([]ToolDefinition, 0, len(descs))
	for _, desc := range descs {
		out = append(out, normalizeToolDescriptor(desc.Name, desc).Definition())
	}
	return out
}

// ToolDefinitions returns the provider-visible definitions surfaced by an
// executor when available.
func ToolDefinitions(executor ToolExecutor) []ToolDefinition {
	if executor == nil {
		return nil
	}
	if provider, ok := executor.(interface{ Definitions() []ToolDefinition }); ok {
		return provider.Definitions()
	}
	if provider, ok := executor.(interface{ ProviderDescriptors() []ToolDescriptor }); ok {
		return ToolDefinitionsFromDescriptors(provider.ProviderDescriptors())
	}
	return nil
}

// SnapshotToolExecutor freezes an executor into a per-turn view when supported.
func SnapshotToolExecutor(executor ToolExecutor) ToolExecutor {
	if executor == nil {
		return nil
	}
	if snapper, ok := executor.(interface{ SnapshotToolExecutor() ToolExecutor }); ok {
		return snapper.SnapshotToolExecutor()
	}
	return executor
}

// Snapshot returns an immutable point-in-time view of the registry suitable for
// per-turn tool execution. Entries are shared because they are published
// immutably; the registry map and hook slices are copied.
func (r *ToolRegistry) Snapshot() *ToolRegistry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := &ToolRegistry{
		entries:      make(map[string]*toolEntry, len(r.entries)),
		middleware:   r.middleware,
		preHooks:     append([]ToolPreExecuteHook(nil), r.preHooks...),
		postHooks:    append([]ToolPostExecuteHook(nil), r.postHooks...),
		errorHooks:   append([]ToolExecuteErrorHook(nil), r.errorHooks...),
		loopRegistry: r.loopRegistry,
	}
	if r.loopConfig != nil {
		cfgCopy := *r.loopConfig
		snapshot.loopConfig = &cfgCopy
	}
	for name, entry := range r.entries {
		snapshot.entries[name] = entry
	}
	return snapshot
}

// SnapshotToolExecutor freezes the registry into a per-turn executor snapshot.
func (r *ToolRegistry) SnapshotToolExecutor() ToolExecutor {
	return r.Snapshot()
}

// EffectiveTraits resolves the runtime-effective traits for a call, applying any
// input-aware trait resolvers on top of the descriptor defaults.
func (r *ToolRegistry) PrepareLoopExecution(ctx context.Context, call ToolCall) (toolloop.Result, bool) {
	r.mu.RLock()
	loopRegistry := r.loopRegistry
	loopConfig := r.loopConfig
	r.mu.RUnlock()
	if loopRegistry == nil || loopConfig == nil {
		return toolloop.Result{}, false
	}
	sessionID := SessionIDFromContext(ctx)
	if sessionID == "" {
		return toolloop.Result{}, false
	}
	loopState := loopRegistry.Get(sessionID)
	result := toolloop.Detect(loopState, call.Name, call.Args, loopConfig)
	if result.Stuck && result.Level == toolloop.Critical {
		return result, true
	}
	toolloop.RecordCall(loopState, call.Name, call.Args, call.ID, loopConfig)
	return result, true
}

func (r *ToolRegistry) RecordLoopOutcome(ctx context.Context, call ToolCall, result, errStr string) {
	r.mu.RLock()
	loopRegistry := r.loopRegistry
	loopConfig := r.loopConfig
	r.mu.RUnlock()
	if loopRegistry == nil || loopConfig == nil {
		return
	}
	sessionID := SessionIDFromContext(ctx)
	if sessionID == "" {
		return
	}
	loopState := loopRegistry.Get(sessionID)
	toolloop.RecordOutcome(loopState, call.Name, call.Args, call.ID, result, errStr, loopConfig)
}

func (r *ToolRegistry) EffectiveTraits(call ToolCall) (traits ToolTraits, ok bool) {
	r.mu.RLock()
	entry, ok := r.entries[call.Name]
	r.mu.RUnlock()
	if !ok || entry == nil {
		return ToolTraits{}, false
	}
	prepared := normalizeToolCall(call)
	traits = normalizeToolDescriptor(call.Name, entry.descriptor).Traits
	validatedArgs, err := entry.validatedArgs(prepared.Args)
	if err != nil {
		traits.ConcurrencySafe = false
		return traits, true
	}
	prepared.Args = validatedArgs
	defer func() {
		if recover() != nil {
			traits.ConcurrencySafe = false
			ok = true
		}
	}()
	if entry.traits.IsConcurrencySafe != nil {
		traits.ConcurrencySafe = entry.traits.IsConcurrencySafe(prepared.Args)
	}
	if entry.traits.IsReadOnly != nil {
		traits.ReadOnly = entry.traits.IsReadOnly(prepared.Args)
	}
	if entry.traits.IsDestructive != nil {
		traits.Destructive = entry.traits.IsDestructive(prepared.Args)
	}
	if entry.traits.InterruptBehavior != nil {
		if behavior := entry.traits.InterruptBehavior(); behavior != "" {
			traits.InterruptBehavior = behavior
		}
	}
	return traits, true
}

func (r *ToolRegistry) Execute(ctx context.Context, call ToolCall) (string, error) {
	r.mu.RLock()
	entry, ok := r.entries[call.Name]
	middleware := r.middleware
	preHooks := append([]ToolPreExecuteHook(nil), r.preHooks...)
	postHooks := append([]ToolPostExecuteHook(nil), r.postHooks...)
	errorHooks := append([]ToolExecuteErrorHook(nil), r.errorHooks...)
	r.mu.RUnlock()
	if !ok || entry == nil || entry.fn == nil {
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}

	prepared := normalizeToolCall(call)
	desc := normalizeToolDescriptor(call.Name, entry.descriptor)

	validatedArgs, err := entry.validatedArgs(prepared.Args)
	if err != nil {
		return "", newToolExecutionError(call.Name, ToolExecutionPhaseSchemaValidation, err)
	}
	prepared.Args = validatedArgs
	if entry.validate != nil {
		if err := entry.validate(ctx, prepared, desc); err != nil {
			return "", newToolExecutionError(call.Name, ToolExecutionPhaseSemanticValidation, err)
		}
	}
	for _, hook := range preHooks {
		nextCall, err := hook(ctx, prepared, desc)
		if err != nil {
			return "", newToolExecutionError(call.Name, ToolExecutionPhasePreExecute, err)
		}
		prepared = normalizeToolCall(nextCall)
		if prepared.Name == "" {
			prepared.Name = call.Name
		}
	}
	if policyPtr, agentID := ToolPolicyFromContext(ctx); policyPtr != nil {
		decision := policyPtr.Evaluate(policy.ToolPolicyRequest{ToolName: prepared.Name, AgentID: agentID, Args: prepared.Args})
		if decision.Action == policy.ToolPolicyDeny || decision.Action == policy.ToolPolicyAsk {
			return "", newToolExecutionError(call.Name, ToolExecutionPhasePreExecute, fmt.Errorf("tool policy %s: %s", decision.Action, decision.Reason))
		}
	}

	rawExec := func(ctx context.Context, c ToolCall) (string, error) {
		return entry.fn(ctx, c.Args)
	}

	result, err := executePhase(middleware, ctx, prepared, rawExec)
	if err != nil {
		return "", runErrorHooks(errorHooks, ctx, prepared, desc, ToolExecutionPhaseExecute, err)
	}
	for _, hook := range postHooks {
		result, err = hook(ctx, prepared, desc, result)
		if err != nil {
			return "", runErrorHooks(errorHooks, ctx, prepared, desc, ToolExecutionPhasePostExecute, err)
		}
	}
	return result, nil
}

func (r *ToolRegistry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.entries))
	for name, entry := range r.entries {
		if entry != nil && entry.fn != nil {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func executePhase(middleware ToolMiddleware, ctx context.Context, call ToolCall, rawExec func(context.Context, ToolCall) (string, error)) (string, error) {
	if middleware != nil {
		return middleware(ctx, call, rawExec)
	}
	return rawExec(ctx, call)
}

func runErrorHooks(hooks []ToolExecuteErrorHook, ctx context.Context, call ToolCall, desc ToolDescriptor, phase ToolExecutionPhase, err error) error {
	wrapped := newToolExecutionError(call.Name, phase, err)
	for _, hook := range hooks {
		next := hook(ctx, call, desc, wrapped)
		if next == nil {
			continue
		}
		if _, ok := next.(*ToolExecutionError); ok {
			wrapped = next
			continue
		}
		wrapped = newToolExecutionError(call.Name, phase, next)
	}
	return wrapped
}

func (r *ToolRegistry) entryForUpdateLocked(name string) *toolEntry {
	if r.entries == nil {
		r.entries = map[string]*toolEntry{}
	}
	if entry, ok := r.entries[name]; ok && entry != nil {
		cloned := &toolEntry{
			fn:              entry.fn,
			descriptor:      cloneToolDescriptor(entry.descriptor),
			providerVisible: entry.providerVisible,
			validate:        entry.validate,
			traits:          entry.traits,
		}
		r.entries[name] = cloned
		return cloned
	}
	entry := &toolEntry{descriptor: cloneToolDescriptor(normalizeToolDescriptor(name, ToolDescriptor{Name: name, Origin: ToolOrigin{Kind: ToolOriginKindUnknown}}))}
	r.entries[name] = entry
	return entry
}

func (e *toolEntry) resetSchemaCache() {
	e.schemaOnce = sync.Once{}
	e.resolvedSchema = nil
	e.schemaErr = nil
}

func (e *toolEntry) validatedArgs(args map[string]any) (map[string]any, error) {
	prepared := normalizeToolArgs(args)
	// Apply parameter aliases before schema validation so the model can use
	// shorthand names (e.g. "depth" instead of "max_depth") without triggering
	// additionalProperties errors from the JSON Schema validator.
	def := e.descriptor.Definition()
	prepared = applyParamAliases(prepared, def)
	resolved, err := e.validationSchema()
	if err != nil || resolved == nil {
		return prepared, err
	}
	if err := resolved.Validate(prepared); err != nil {
		if sanitized, ok := sanitizeParameterlessToolArgs(prepared, def); ok {
			if retryErr := resolved.Validate(sanitized); retryErr == nil {
				return sanitized, nil
			}
		}
		return nil, err
	}
	return prepared, nil
}

func (e *toolEntry) validationSchema() (*jsonschema.Resolved, error) {
	desc := normalizeToolDescriptor(e.descriptor.Name, e.descriptor)
	if !descriptorHasValidationSchema(desc) {
		return nil, nil
	}
	e.schemaOnce.Do(func() {
		schemaMap := toolInputSchemaMap(desc.Definition())
		b, err := json.Marshal(schemaMap)
		if err != nil {
			e.schemaErr = err
			return
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(b, &schema); err != nil {
			e.schemaErr = err
			return
		}
		e.resolvedSchema, e.schemaErr = schema.Resolve(nil)
	})
	return e.resolvedSchema, e.schemaErr
}

func ArgString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key]; ok {
		switch t := v.(type) {
		case string:
			return t
		default:
			b, _ := json.Marshal(v)
			return string(b)
		}
	}
	return ""
}

func ArgInt(args map[string]any, key string, def int) int {
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok {
		return def
	}
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		i, err := strconv.Atoi(t)
		if err == nil {
			return i
		}
	}
	return def
}

func normalizeToolDescriptor(name string, desc ToolDescriptor) ToolDescriptor {
	if desc.Name == "" {
		desc.Name = name
	}
	if desc.Origin.Kind == "" {
		desc.Origin.Kind = ToolOriginKindUnknown
	}
	switch ToolExposureMode(strings.ToLower(strings.TrimSpace(string(desc.Exposure)))) {
	case ToolExposureModeInline:
		desc.Exposure = ToolExposureModeInline
	case ToolExposureModeDeferred:
		desc.Exposure = ToolExposureModeDeferred
	case ToolExposureModeAuto:
		desc.Exposure = ToolExposureModeAuto
	default:
		desc.Exposure = ""
	}
	if desc.Traits.InterruptBehavior == "" {
		desc.Traits.InterruptBehavior = ToolInterruptBehaviorBlock
	}
	return desc
}

func descriptorFromDefinition(name string, def ToolDefinition) ToolDescriptor {
	if def.Name == "" {
		def.Name = name
	}
	return normalizeToolDescriptor(name, ToolDescriptor{
		Name:            def.Name,
		Description:     def.Description,
		Parameters:      cloneToolParameters(def.Parameters),
		InputJSONSchema: cloneJSONMap(def.InputJSONSchema),
		ParamAliases:    cloneStringMap(def.ParamAliases),
		Origin:          ToolOrigin{Kind: ToolOriginKindBuiltin},
	})
}

func toolInputSchemaMap(d ToolDefinition) map[string]any {
	if len(d.InputJSONSchema) > 0 {
		schema := cloneJSONMap(d.InputJSONSchema)
		if schema == nil {
			schema = map[string]any{}
		}
		if _, ok := schema["type"]; !ok {
			schema["type"] = "object"
		}
		if _, ok := schema["properties"]; !ok {
			schema["properties"] = map[string]any{}
		}
		return schema
	}

	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": false,
	}
	props := schema["properties"].(map[string]any)
	for k, v := range d.Parameters.Properties {
		props[k] = toolParamPropSchemaMap(v)
	}
	if len(d.Parameters.Required) > 0 {
		required := make([]string, len(d.Parameters.Required))
		copy(required, d.Parameters.Required)
		schema["required"] = required
	}
	return schema
}

func toolParamPropSchemaMap(v ToolParamProp) map[string]any {
	prop := map[string]any{"type": v.Type}
	if v.Description != "" {
		prop["description"] = v.Description
	}
	if len(v.Enum) > 0 {
		prop["enum"] = append([]string(nil), v.Enum...)
	}
	if v.Items != nil {
		prop["items"] = toolParamPropSchemaMap(*v.Items)
	}
	if v.Default != nil {
		prop["default"] = v.Default
	}
	return prop
}

func cloneToolDescriptor(desc ToolDescriptor) ToolDescriptor {
	desc.Parameters = cloneToolParameters(desc.Parameters)
	desc.InputJSONSchema = cloneJSONMap(desc.InputJSONSchema)
	desc.ParamAliases = cloneStringMap(desc.ParamAliases)
	return desc
}

func cloneToolParameters(params ToolParameters) ToolParameters {
	clone := ToolParameters{
		Type: params.Type,
	}
	if len(params.Properties) > 0 {
		clone.Properties = make(map[string]ToolParamProp, len(params.Properties))
		for k, v := range params.Properties {
			clone.Properties[k] = cloneToolParamProp(v)
		}
	}
	if len(params.Required) > 0 {
		clone.Required = append([]string(nil), params.Required...)
	}
	return clone
}

func cloneToolParamProp(prop ToolParamProp) ToolParamProp {
	clone := prop
	if len(prop.Enum) > 0 {
		clone.Enum = append([]string(nil), prop.Enum...)
	}
	if prop.Items != nil {
		items := cloneToolParamProp(*prop.Items)
		clone.Items = &items
	}
	clone.Default = cloneAny(prop.Default)
	return clone
}

func cloneAny(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[k] = cloneAny(v)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, v := range t {
			out[i] = cloneAny(v)
		}
		return out
	case []string:
		return append([]string(nil), t...)
	case []int:
		return append([]int(nil), t...)
	case []float64:
		return append([]float64(nil), t...)
	case []bool:
		return append([]bool(nil), t...)
	default:
		return v
	}
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func cloneJSONMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

func descriptorHasValidationSchema(desc ToolDescriptor) bool {
	return len(desc.InputJSONSchema) > 0 || desc.Parameters.Type != "" || len(desc.Parameters.Properties) > 0 || len(desc.Parameters.Required) > 0
}

func hasTraitResolvers(traits ToolTraitResolvers) bool {
	return traits.IsConcurrencySafe != nil || traits.IsReadOnly != nil || traits.IsDestructive != nil || traits.InterruptBehavior != nil
}

// applyParamAliases normalizes tool call arguments by:
//  1. Resolving explicit per-tool aliases (e.g. "depth" → "max_depth")
//  2. Converting camelCase keys to snake_case when the snake_case form is
//     a known parameter (e.g. "maxDepth" → "max_depth")
//
// Unknown keys that don't match any alias or camelCase→snake_case mapping
// are left untouched so the schema validator can still report them.
func applyParamAliases(args map[string]any, def ToolDefinition) map[string]any {
	if len(args) == 0 {
		return args
	}
	// Build the set of canonical parameter names from the schema. Some tools
	// (notably generated gRPC tools) preserve their top-level schema only in
	// InputJSONSchema, so include both schema representations.
	canonical := make(map[string]bool, len(def.Parameters.Properties))
	for k := range def.Parameters.Properties {
		canonical[k] = true
	}
	if props, ok := def.InputJSONSchema["properties"].(map[string]any); ok {
		for k := range props {
			canonical[k] = true
		}
	}
	if len(canonical) == 0 {
		return args
	}

	normalized := make(map[string]any, len(args))
	for k, v := range args {
		// Already a canonical name — keep as-is.
		if canonical[k] {
			normalized[k] = v
			continue
		}
		// Try explicit alias.
		if target, ok := def.ParamAliases[k]; ok {
			if _, exists := normalized[target]; !exists {
				normalized[target] = v
			}
			continue
		}
		// Try camelCase → snake_case.
		snake := camelToSnake(k)
		if snake != k && canonical[snake] {
			if _, exists := normalized[snake]; !exists {
				normalized[snake] = v
			}
			continue
		}
		// Unknown key — pass through for schema validator to catch.
		normalized[k] = v
	}
	return normalized
}

// camelToSnake converts camelCase or PascalCase to snake_case.
// e.g. "maxDepth" → "max_depth", "contextLines" → "context_lines".
func camelToSnake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteByte(byte(r - 'A' + 'a'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizeToolCall(call ToolCall) ToolCall {
	call.Name = strings.TrimSpace(call.Name)
	call.Args = normalizeToolArgs(call.Args)
	return call
}

func normalizeToolArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	cloned := make(map[string]any, len(args))
	for k, v := range args {
		cloned[k] = v
	}
	return cloned
}

func sanitizeParameterlessToolArgs(args map[string]any, def ToolDefinition) (map[string]any, bool) {
	if len(args) == 0 || !isParameterlessToolDefinition(def) {
		return args, false
	}
	for key := range args {
		if strings.TrimSpace(key) != "" {
			return args, false
		}
	}
	return map[string]any{}, true
}

func isParameterlessToolDefinition(def ToolDefinition) bool {
	schema := toolInputSchemaMap(def)
	props, _ := schema["properties"].(map[string]any)
	if len(props) > 0 {
		return false
	}
	switch required := schema["required"].(type) {
	case []string:
		return len(required) == 0
	case []any:
		return len(required) == 0
	case nil:
		return true
	default:
		return false
	}
}

func newToolExecutionError(name string, phase ToolExecutionPhase, err error) error {
	if err == nil {
		return nil
	}
	if existing, ok := err.(*ToolExecutionError); ok {
		return existing
	}
	return &ToolExecutionError{ToolName: name, Phase: phase, Cause: err}
}

// NormalizeGeminiToolSchema removes JSON Schema constructs rejected by Gemini's
// function declaration schema while preserving the object/property structure.
func NormalizeGeminiToolSchema(defs []ToolDefinition) []ToolDefinition {
	return normalizeToolSchemas(defs, geminiUnsupportedSchemaKeywords())
}

func geminiUnsupportedSchemaKeywords() map[string]bool {
	return map[string]bool{
		"$schema": true, "$id": true, "$defs": true, "definitions": true,
		"oneOf": true, "anyOf": true, "allOf": true, "$ref": true,
		"nullable": true, "examples": true, "default": true,
	}
}

// NormalizeStrictOpenAIToolSchema strips schema metadata commonly rejected by
// strict OpenAI-compatible providers while leaving validation-relevant fields.
func NormalizeStrictOpenAIToolSchema(defs []ToolDefinition) []ToolDefinition {
	return normalizeToolSchemas(defs, map[string]bool{
		"$schema": true, "$id": true, "$defs": true, "definitions": true,
	})
}

func normalizeToolSchemas(defs []ToolDefinition, strip map[string]bool) []ToolDefinition {
	if len(defs) == 0 {
		return nil
	}
	out := make([]ToolDefinition, len(defs))
	for i, def := range defs {
		out[i] = def
		out[i].Parameters = cloneToolParameters(def.Parameters)
		out[i].InputJSONSchema = sanitizeSchemaMap(cloneJSONMap(def.InputJSONSchema), strip)
		out[i].ParamAliases = cloneStringMap(def.ParamAliases)
		if len(out[i].InputJSONSchema) > 0 {
			sanitizeRequiredAgainstProperties(out[i].InputJSONSchema)
		}
	}
	return out
}

func sanitizeSchemaMap(schema map[string]any, strip map[string]bool) map[string]any {
	if len(schema) == 0 {
		return schema
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		if strip[k] {
			continue
		}
		out[k] = sanitizeSchemaValue(v, strip)
	}
	return out
}

func sanitizeSchemaValue(v any, strip map[string]bool) any {
	switch t := v.(type) {
	case map[string]any:
		return sanitizeSchemaMap(t, strip)
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			out = append(out, sanitizeSchemaValue(item, strip))
		}
		return out
	default:
		return v
	}
}

func sanitizeRequiredAgainstProperties(schema map[string]any) {
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		delete(schema, "required")
		return
	}
	required, ok := schema["required"].([]any)
	if !ok {
		return
	}
	filtered := make([]any, 0, len(required))
	for _, item := range required {
		name, ok := item.(string)
		if ok && props[name] != nil {
			filtered = append(filtered, name)
		}
	}
	if len(filtered) == 0 {
		delete(schema, "required")
		return
	}
	schema["required"] = filtered
}
