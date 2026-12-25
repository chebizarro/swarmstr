// Package sdk defines the host API surface exposed to Goja (JS) plugins.
//
// Plugins receive a single object – the "host" – whose namespaced methods
// are described here as Go interfaces.  The Goja runtime wires concrete
// implementations of these interfaces into the JS global scope.
//
// JS plugin entry-point contract:
//
//	exports.manifest = {
//	    id:          "my-plugin",
//	    version:     "1.0.0",
//	    description: "what this plugin does",
//	    tools:       [{ name: "tool_name", description: "...", parameters: {...} }],
//	};
//
//	exports.invoke = async function(toolName, args, ctx) {
//	    // return any JSON-serialisable value
//	};
package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	pluginmanifest "metiq/internal/plugins/manifest"
)

type contextKey string

const (
	channelReplyTargetContextKey      contextKey = "channel-reply-target"
	channelCredentialWriterContextKey contextKey = "channel-credential-writer"
)

// HostAPIVersion is the negotiated semver for the plugin-visible host surface.
// It is shared with package manifest compatibility checks.
const HostAPIVersion = pluginmanifest.HostPluginAPIVersion

// WithChannelReplyTarget stores a channel-specific recipient/session hint in ctx.
// ChannelHandle implementations that need explicit recipient routing (for
// example email) can read this value in Send() to avoid cross-session races.
func WithChannelReplyTarget(ctx context.Context, target string) context.Context {
	if ctx == nil || target == "" {
		return ctx
	}
	return context.WithValue(ctx, channelReplyTargetContextKey, target)
}

// ChannelReplyTarget returns the recipient/session hint previously set by
// WithChannelReplyTarget.
func ChannelReplyTarget(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(channelReplyTargetContextKey).(string)
	return v
}

// ErrCredentialNotWritable reports that the host cannot durably persist a
// credential, e.g. because its config field holds a literal value rather than
// a stored-secret reference.
var ErrCredentialNotWritable = errors.New("channel credential is not writable")

// ChannelCredentialWriter durably replaces credentials a channel rotates
// itself (for example OAuth refresh tokens). The host installs one on the
// Connect ctx. field is the channel config key the credential was read from;
// only fields configured as stored-secret references are writable, others
// fail with ErrCredentialNotWritable.
type ChannelCredentialWriter interface {
	PersistCredential(ctx context.Context, field, value string) error
}

// WithChannelCredentialWriter attaches the host credential writer to ctx.
// ChannelHealth describes observed transport health, separately from the
// lifecycle of the handle that owns the connection. Do not put provider errors
// or credentials in health reports.
type ChannelHealth string

const (
	ChannelConnecting   ChannelHealth = "connecting"
	ChannelConnected    ChannelHealth = "connected"
	ChannelDisconnected ChannelHealth = "disconnected"
	ChannelAuthFailed   ChannelHealth = "auth_failed"
)

type channelHealthKey struct{}

// ErrChannelAuthentication marks a protocol-level credential rejection.
var ErrChannelAuthentication = errors.New("channel authentication rejected")

// ReportChannelTransportFailure reports a broken connection or a known
// authentication rejection without exposing the transport error itself.
func ReportChannelTransportFailure(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	health := ChannelDisconnected
	if errors.Is(err, ErrChannelAuthentication) {
		health = ChannelAuthFailed
	}
	ReportChannelHealth(ctx, health)
}

// WithChannelHealthReporter installs the owning account generation's sink.
func WithChannelHealthReporter(ctx context.Context, report func(ChannelHealth)) context.Context {
	return context.WithValue(ctx, channelHealthKey{}, report)
}

// ReportChannelHealth records a transition from an existing transport callback
// or receive loop. Providers must not start polling to obtain health.
func ReportChannelHealth(ctx context.Context, health ChannelHealth) {
	switch health {
	case ChannelConnecting, ChannelConnected, ChannelDisconnected, ChannelAuthFailed:
		if report, ok := ctx.Value(channelHealthKey{}).(func(ChannelHealth)); ok && report != nil {
			report(health)
		}
	}
}

func WithChannelCredentialWriter(ctx context.Context, writer ChannelCredentialWriter) context.Context {
	if ctx == nil || writer == nil {
		return ctx
	}
	return context.WithValue(ctx, channelCredentialWriterContextKey, writer)
}

// ChannelCredentialWriterFrom returns the writer installed on ctx, or nil.
func ChannelCredentialWriterFrom(ctx context.Context) ChannelCredentialWriter {
	if ctx == nil {
		return nil
	}
	writer, _ := ctx.Value(channelCredentialWriterContextKey).(ChannelCredentialWriter)
	return writer
}

// ─── Host API namespaces ──────────────────────────────────────────────────────

// NostrHost provides Nostr I/O to a plugin.
type NostrHost interface {
	// Publish broadcasts a signed Nostr event.  The map must be a valid NIP-01
	// event object; the host signs it with the agent's key.
	Publish(ctx context.Context, event map[string]any) error

	// FetchOne fetches up to limit events matching filter from configured relays.
	// filter follows NIP-01 REQ filter schema (kinds, authors, #e, etc.).
	Fetch(ctx context.Context, filter map[string]any, limit int) ([]map[string]any, error)

	// Encrypt encrypts content for recipientPubkey using NIP-04.
	Encrypt(ctx context.Context, recipientPubkey, content string) (string, error)

	// Decrypt decrypts a NIP-04 encrypted payload from senderPubkey.
	Decrypt(ctx context.Context, senderPubkey, ciphertext string) (string, error)
}

// ConfigHost provides read-only config access to a plugin.
// Plugins may not write config; that requires a control-plane event.
type ConfigHost interface {
	// Get returns the value at dot-notation key (e.g. "agent.default_model").
	// Returns nil if the key does not exist.
	Get(key string) any
}

// HTTPHost provides outbound HTTP to a plugin.
type HTTPHost interface {
	// Get performs an HTTP GET. Returns (statusCode, bodyBytes, error).
	Get(ctx context.Context, url string, headers map[string]string) (int, []byte, error)

	// Post performs an HTTP POST with body. Returns (statusCode, bodyBytes, error).
	Post(ctx context.Context, url string, body []byte, headers map[string]string) (int, []byte, error)
}

// StorageHost provides durable key-value storage scoped to a plugin.
type StorageHost interface {
	// Get returns the stored value for key, or nil if not set.
	Get(ctx context.Context, key string) ([]byte, error)

	// Set stores value under key.
	Set(ctx context.Context, key string, value []byte) error

	// Del removes key.
	Del(ctx context.Context, key string) error
}

// LogHost provides structured logging from plugin code.
type LogHost interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// AgentHost provides LLM completion from within a plugin.
type AgentHost interface {
	// Complete sends prompt to the configured LLM and returns the text reply.
	Complete(ctx context.Context, prompt string, opts CompletionOpts) (string, error)
}

// SessionHost exposes narrow session inspection/control primitives to plugins.
// Implementations should only surface data scoped to the invoking user/session.
type SessionHost interface {
	List(ctx context.Context, filter map[string]any) ([]map[string]any, error)
	Get(ctx context.Context, sessionID string) (map[string]any, error)
	Append(ctx context.Context, sessionID string, message map[string]any) error
}

// TaskHost exposes task/workflow metadata to plugins.
type TaskHost interface {
	List(ctx context.Context, filter map[string]any) ([]map[string]any, error)
	Get(ctx context.Context, taskID string) (map[string]any, error)
	Update(ctx context.Context, taskID string, patch map[string]any) (map[string]any, error)
}

// MemoryHost exposes memory search/store operations to plugins.
type MemoryHost interface {
	Search(ctx context.Context, query string, opts map[string]any) ([]map[string]any, error)
	Store(ctx context.Context, item map[string]any) (map[string]any, error)
}

// WebSearchHost exposes policy-aware web search/fetch operations to plugins.
type WebSearchHost interface {
	Search(ctx context.Context, query string, opts map[string]any) ([]map[string]any, error)
	Fetch(ctx context.Context, url string, opts map[string]any) (map[string]any, error)
}

// SecurityHost exposes host-owned security analysis without granting plugins
// direct access to security configuration or enforcement internals.
type SecurityHost interface {
	AnalyzeCommand(ctx context.Context, request map[string]any) (map[string]any, error)
	CheckPath(ctx context.Context, request map[string]any) (map[string]any, error)
}

// ExecApprovalHost evaluates or submits an execution approval request. The host
// remains authoritative; plugins cannot resolve approvals through this surface.
type ExecApprovalHost interface {
	Evaluate(ctx context.Context, request map[string]any) (map[string]any, error)
	Request(ctx context.Context, request map[string]any) (map[string]any, error)
}

// DoctorHost exposes read-only runtime diagnostics suitable for plugin setup
// and support flows.
type DoctorHost interface {
	Run(ctx context.Context, request map[string]any) ([]map[string]any, error)
}

// ProviderAuthHost exposes scoped provider-auth lifecycle operations. Concrete
// hosts must scope records to the invoking plugin and never return raw secrets.
type ProviderAuthHost interface {
	Status(ctx context.Context, providerID string) (map[string]any, error)
	Start(ctx context.Context, providerID string, request map[string]any) (map[string]any, error)
	Clear(ctx context.Context, providerID string) error
}

// ─── Supporting types ─────────────────────────────────────────────────────────

// CompletionOpts controls how a plugin-initiated completion is run.
type CompletionOpts struct {
	// Model overrides the default model for this call.  Empty = use default.
	Model string `json:"model,omitempty"`

	// SystemPrompt prepended before the user prompt.
	SystemPrompt string `json:"system_prompt,omitempty"`

	// MaxTokens limits the response length.  0 = provider default.
	MaxTokens int `json:"max_tokens,omitempty"`
}

// ─── Host bundle ─────────────────────────────────────────────────────────────

// Host bundles all namespace APIs passed to a plugin VM on initialisation.
type Host struct {
	Nostr        NostrHost
	Config       ConfigHost
	HTTP         HTTPHost
	Storage      StorageHost
	Log          LogHost
	Agent        AgentHost
	Session      SessionHost
	Task         TaskHost
	Memory       MemoryHost
	WebSearch    WebSearchHost
	Security     SecurityHost
	ExecApproval ExecApprovalHost
	Doctor       DoctorHost
	ProviderAuth ProviderAuthHost
}

type HostAPIInfo struct {
	Version    string   `json:"version"`
	Namespaces []string `json:"namespaces"`
}

func (p Permissions) APIInfo() HostAPIInfo {
	return HostAPIInfo{Version: HostAPIVersion, Namespaces: p.AllowedNamespaces()}
}

// ─── Plugin manifest & invocation ────────────────────────────────────────────

// Manifest describes a Goja plugin (read from exports.manifest in the script).
//
// Surfaces carries the optional schema-v4 UI-surface contribution block
// (board widgets, data bindings, action verbs, session-action verbs). It is
// nil for plugins that declare no UI surfaces, preserving back-compat.
type Manifest struct {
	ID          string                               `json:"id"`
	Version     string                               `json:"version"`
	Description string                               `json:"description,omitempty"`
	Tools       []ToolSchema                         `json:"tools,omitempty"`
	Permissions Permissions                          `json:"permissions,omitempty"`
	Surfaces    *pluginmanifest.SurfaceContributions `json:"surfaces,omitempty"`
}

// Permissions declares which sensitive SDK host namespaces a plugin may use.
//
// JSON accepts either an object, e.g.
//
//	{"network":{"allow_all":true},"storage":true}
//
// or a string array for development compatibility, e.g. ["*"] or
// ["network", "storage"].
type Permissions struct {
	All          bool               `json:"all,omitempty"`
	Network      *NetworkPermission `json:"network,omitempty"`
	HTTP         bool               `json:"http,omitempty"`
	Config       bool               `json:"config,omitempty"`
	Storage      bool               `json:"storage,omitempty"`
	Nostr        *NostrPermission   `json:"nostr,omitempty"`
	Agent        bool               `json:"agent,omitempty"`
	Session      bool               `json:"session,omitempty"`
	Task         bool               `json:"task,omitempty"`
	Memory       bool               `json:"memory,omitempty"`
	WebSearch    bool               `json:"web_search,omitempty"`
	Security     bool               `json:"security,omitempty"`
	ExecApproval bool               `json:"exec_approval,omitempty"`
	Doctor       bool               `json:"doctor,omitempty"`
	ProviderAuth bool               `json:"provider_auth,omitempty"`
}

type NetworkPermission struct {
	Hosts    []string `json:"hosts,omitempty"`
	AllowAll bool     `json:"allow_all,omitempty"`
}

type NostrPermission struct {
	Publish   bool `json:"publish,omitempty"`
	Subscribe bool `json:"subscribe,omitempty"`
	Encrypt   bool `json:"encrypt,omitempty"`
	Sign      bool `json:"sign,omitempty"`
}

func (p *Permissions) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err == nil {
		for _, name := range names {
			p.allowName(name)
		}
		return nil
	}
	type alias Permissions
	var obj alias
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	*p = Permissions(obj)
	return nil
}

func (p *Permissions) allowName(name string) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "*", "all":
		p.All = true
	case "network", "http":
		p.Network = &NetworkPermission{AllowAll: true}
		p.HTTP = true
	case "config":
		p.Config = true
	case "storage":
		p.Storage = true
	case "nostr":
		p.Nostr = &NostrPermission{Publish: true, Subscribe: true, Encrypt: true, Sign: true}
	case "agent":
		p.Agent = true
	case "session", "sessions":
		p.Session = true
	case "task", "tasks":
		p.Task = true
	case "memory":
		p.Memory = true
	case "web_search", "websearch", "web-search":
		p.WebSearch = true
	case "security":
		p.Security = true
	case "exec_approval", "execapproval", "exec-approval":
		p.ExecApproval = true
	case "doctor", "runtime_doctor", "runtime-doctor":
		p.Doctor = true
	case "provider_auth", "providerauth", "provider-auth":
		p.ProviderAuth = true
	}
}

func (p Permissions) Allows(namespace string) bool {
	if p.All {
		return true
	}
	switch namespace {
	case "log":
		return true
	case "config":
		return p.Config
	case "http":
		return p.HTTP || p.Network != nil
	case "storage":
		return p.Storage
	case "nostr":
		return p.Nostr != nil
	case "agent":
		return p.Agent
	case "session":
		return p.Session
	case "task":
		return p.Task
	case "memory":
		return p.Memory
	case "webSearch":
		return p.WebSearch || p.Network != nil
	case "security":
		return p.Security
	case "execApproval":
		return p.ExecApproval
	case "doctor":
		return p.Doctor
	case "providerAuth":
		return p.ProviderAuth
	default:
		return false
	}
}

func (p Permissions) AllowedNamespaces() []string {
	candidates := []string{"log", "config", "http", "storage", "nostr", "agent", "session", "task", "memory", "webSearch", "security", "execApproval", "doctor", "providerAuth"}
	out := make([]string, 0, len(candidates))
	for _, namespace := range candidates {
		if p.Allows(namespace) {
			out = append(out, namespace)
		}
	}
	return out
}

// ValidateManifest checks the basic plugin manifest contract expected by the
// runtime and tool registry.
func ValidateManifest(m Manifest) error {
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("manifest.id is required")
	}
	seenTools := make(map[string]struct{}, len(m.Tools))
	for i, tool := range m.Tools {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			return fmt.Errorf("manifest.tools[%d].name is required", i)
		}
		if _, exists := seenTools[name]; exists {
			return fmt.Errorf("manifest.tools[%d].name %q is duplicated", i, name)
		}
		seenTools[name] = struct{}{}
		if err := ValidateToolSchema(tool); err != nil {
			return fmt.Errorf("manifest.tools[%d]: %w", i, err)
		}
	}
	// Validate optional schema-v4 UI-surface contributions (no-op when nil).
	if surfErrs := pluginmanifest.ValidateSurfaceContributions(m.ID, m.Surfaces); len(surfErrs) > 0 {
		return fmt.Errorf("manifest.surfaces: %w", surfErrs)
	}
	return nil
}

// ToolSchema describes a single tool that the plugin exposes to the agent.
type ToolSchema struct {
	// Name is the tool identifier used in tool-call dispatch.
	Name string `json:"name"`

	// Description is surfaced to the LLM to help it decide when to use the tool.
	Description string `json:"description"`

	// Parameters is a JSON Schema object describing the tool's arguments.
	Parameters map[string]any `json:"parameters,omitempty"`
}

// ValidateToolSchema checks a plugin tool declaration for structural problems
// that would break prompt exposure or runtime schema validation.
func ValidateToolSchema(tool ToolSchema) error {
	if strings.TrimSpace(tool.Name) == "" {
		return fmt.Errorf("tool name is required")
	}
	if len(tool.Parameters) == 0 {
		return nil
	}
	if rawType, ok := tool.Parameters["type"]; ok {
		typeName, ok := rawType.(string)
		if !ok || strings.TrimSpace(typeName) == "" {
			return fmt.Errorf("parameters.type must be a non-empty string")
		}
		if !strings.EqualFold(typeName, "object") {
			return fmt.Errorf("parameters.type must be object")
		}
	}
	if rawProps, ok := tool.Parameters["properties"]; ok {
		if _, ok := rawProps.(map[string]any); !ok {
			return fmt.Errorf("parameters.properties must be an object")
		}
	}
	if rawRequired, ok := tool.Parameters["required"]; ok {
		switch vals := rawRequired.(type) {
		case []string:
			for _, item := range vals {
				if strings.TrimSpace(item) == "" {
					return fmt.Errorf("parameters.required must not contain empty items")
				}
			}
		case []any:
			for _, item := range vals {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return fmt.Errorf("parameters.required must be an array of strings")
				}
			}
		default:
			return fmt.Errorf("parameters.required must be an array of strings")
		}
	}
	return nil
}

// InvokeRequest is the structured call passed to exports.invoke().
type InvokeRequest struct {
	// Tool is the tool name selected by the LLM.
	Tool string `json:"tool"`

	// Args is the validated, parsed argument map.
	Args map[string]any `json:"args"`

	// Meta carries optional caller metadata (session_id, caller_pubkey, etc.).
	Meta map[string]any `json:"meta,omitempty"`
}

// InvokeResult wraps the return value from exports.invoke().
type InvokeResult struct {
	// Value is any JSON-serialisable return value.
	Value any `json:"value"`

	// Error is set when the JS function threw or returned an Error object.
	Error string `json:"error,omitempty"`
}

// ─── Channel plugin interface ─────────────────────────────────────────────────

// InboundChannelMessage is a normalised inbound message delivered by a channel plugin.
// It mirrors channels.InboundMessage but is defined here to avoid import cycles.
type InboundChannelMessage struct {
	// ChannelID is the registry key for the channel instance.
	ChannelID string
	// SenderID is a string identifier for the sender (platform-specific).
	SenderID string
	// Text is the plain-text content of the message.
	Text string
	// EventID is an optional platform-native message ID.
	EventID string
	// CreatedAt is the UNIX timestamp of the message.
	CreatedAt int64
	// ThreadID is an optional thread or conversation ID (platform-specific).
	ThreadID string
	// ReplyToEventID is the EventID of the message being replied to, if any.
	ReplyToEventID string
	// MediaURL is an optional URL of an attached media file (image, audio, etc.).
	MediaURL string
	// MediaMIME is the MIME type of the attached media, if present.
	MediaMIME string
	// Attachments contains bounded, sniffed bytes staged by the adapter.
	Attachments []InboundAttachment
	// LoadAttachment is a lazy adapter-owned loader, invoked only after host admission.
	LoadAttachment func(context.Context) (InboundAttachment, error)
}

type InboundAttachment struct {
	Name string
	MIME string
	Data []byte
}

// VoiceNoteHandle optionally sends audio with native voice-note metadata.
type VoiceNoteHandle interface {
	SendVoiceNote(context.Context, []byte, string, VoiceNoteMetadata) error
}

type VoiceNoteMetadata struct {
	DurationSeconds float64
	Waveform        []byte
}

// ─── Shared outbound media contract ──────────────────────────────────────────

// MediaPayloadInput describes one outbound media reference for channel plugins.
type MediaPayloadInput struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
}

// MediaPayload is the legacy-compatible media field shape consumed by channel
// send helpers. Single-item fields mirror the first media entry; plural fields
// carry the full media sequence.
type MediaPayload struct {
	MediaPath  string   `json:"media_path,omitempty"`
	MediaType  string   `json:"media_type,omitempty"`
	MediaURL   string   `json:"media_url,omitempty"`
	MediaPaths []string `json:"media_paths,omitempty"`
	MediaURLs  []string `json:"media_urls,omitempty"`
	MediaTypes []string `json:"media_types,omitempty"`
}

// MediaLimits declares host-enforced channel media validation limits.
type MediaLimits struct {
	MaxBytes     int64    `json:"max_bytes,omitempty"`
	MaxItems     int      `json:"max_items,omitempty"`
	AllowedMIMEs []string `json:"allowed_mimes,omitempty"`
}

// DirectTextMediaPayload is the shared outbound contract for direct channels
// that send text plus optional media references to one recipient.
type DirectTextMediaPayload struct {
	To        string              `json:"to"`
	Text      string              `json:"text,omitempty"`
	Media     []MediaPayloadInput `json:"media,omitempty"`
	ReplyToID string              `json:"reply_to_id,omitempty"`
	AccountID string              `json:"account_id,omitempty"`
}

// ─── Channel capabilities ─────────────────────────────────────────────────────

// DraftTextHandle opts a real adapter into receipt-backed text previews.
// Return zero when a draft edit cannot preserve normal delivery shape.
// This does not replace the advertised edit capability or receipt checks.
type DraftTextHandle interface {
	DraftTextLimit(threadID string) int
}

// ChannelCapabilities declares which optional features a channel plugin supports.
// Callers check capabilities before invoking optional ChannelHandle methods.
type ChannelCapabilities struct {
	// Typing indicates the channel supports sending typing indicators.
	Typing bool
	// Reactions indicates the channel supports adding emoji reactions to messages.
	Reactions bool
	// Reply indicates the channel supports replying to a specific message.
	// It is independent from Threads: many direct-message transports support
	// reply context without exposing a threaded conversation model.
	Reply bool
	// Threads indicates the channel supports threaded conversations.
	Threads bool
	// Audio indicates the channel can deliver voice/audio messages.
	Audio bool
	// Edit indicates the channel supports editing previously sent messages.
	Edit bool
	// MultiAccount indicates the plugin supports multiple account instances.
	MultiAccount bool
	// E2EEncryption indicates the channel supports end-to-end encrypted messages
	// via NIP-44. When true the runtime will wrap the handle with EncryptedHandle.
	E2EEncryption bool
	// Media indicates the channel can deliver outbound media payloads.
	Media bool
	// DirectTextMedia indicates the channel supports the shared direct text/media
	// outbound contract (text plus one or more media references).
	DirectTextMedia bool
}

// ChannelPluginWithCapabilities is an optional extension of ChannelPlugin.
// Plugins that implement this interface advertise their capabilities so the
// dispatcher can gate optional features without runtime errors.
type ChannelPluginWithCapabilities interface {
	ChannelPlugin
	// Capabilities returns the feature set supported by this plugin.
	Capabilities() ChannelCapabilities
}

// ─── Optional ChannelHandle extensions ───────────────────────────────────────
//
// These interfaces are optional extensions for ChannelHandle.  The dispatcher
// uses interface assertions to check for support before calling them.  Existing
// plugins that only implement ChannelHandle (Send + Close) continue to work.

// TypingHandle is implemented by channels that support typing indicators.
type TypingHandle interface {
	ChannelHandle
	// SendTyping sends a typing indicator to the channel.  Duration hints how
	// long the indicator should be displayed; 0 means "brief".
	SendTyping(ctx context.Context, durationMS int) error
}

// ReactionHandle is implemented by channels that support emoji reactions.
type ReactionHandle interface {
	ChannelHandle
	// AddReaction attaches an emoji reaction to a message.
	// eventID is the platform-native ID of the target message.
	AddReaction(ctx context.Context, eventID, emoji string) error
	// RemoveReaction removes a previously added reaction.
	RemoveReaction(ctx context.Context, eventID, emoji string) error
}

// AudioHandle is implemented by channels that can deliver audio messages.
type AudioHandle interface {
	ChannelHandle
	// SendAudio delivers raw audio bytes to the channel.
	// format is the audio format (e.g. "mp3", "ogg", "wav").
	SendAudio(ctx context.Context, audio []byte, format string) error
}

// MediaHandle is implemented by channels that support the shared direct
// text/media outbound contract.
type MediaHandle interface {
	ChannelHandle
	// SendMedia delivers text plus one or more media references to the channel.
	SendMedia(ctx context.Context, payload DirectTextMediaPayload) error
}

// EditHandle is implemented by channels that support message editing.
type EditHandle interface {
	ChannelHandle
	// EditMessage replaces the content of a previously sent message.
	EditMessage(ctx context.Context, eventID, newText string) error
}

// DeleteMessageHandle is implemented by channels that support deleting or
// retracting previously sent messages.
type DeleteMessageHandle interface {
	ChannelHandle
	// DeleteMessage deletes the platform-native message identified by eventID.
	DeleteMessage(ctx context.Context, eventID string) error
}

// ReplyHandle is implemented by channels that can attach a reply to one
// specific platform-native message without claiming threaded conversations.
type ReplyHandle interface {
	ChannelHandle
	SendReply(ctx context.Context, eventID, text string) error
}

// ThreadHandle is implemented by channels that support threaded replies.
type ThreadHandle interface {
	ChannelHandle
	// SendInThread sends a reply within an existing thread.
	// threadID is the platform-native thread or conversation ID.
	SendInThread(ctx context.Context, threadID, text string) error
}

// ValidateChannelCapabilityContract rejects advertised capabilities for which
// the connected handle does not implement the corresponding optional contract.
// This keeps channel discovery honest and prevents late runtime failures.
func ValidateChannelCapabilityContract(capabilities ChannelCapabilities, handle ChannelHandle) error {
	if handle == nil {
		return fmt.Errorf("channel handle is nil")
	}
	checks := []struct {
		enabled bool
		name    string
		valid   bool
	}{
		{capabilities.Typing, "typing", implements[TypingHandle](handle)},
		{capabilities.Reactions, "reactions", implements[ReactionHandle](handle)},
		{capabilities.Reply, "reply", implements[ReplyHandle](handle)},
		{capabilities.Threads, "threads", implements[ThreadHandle](handle)},
		{capabilities.Audio, "audio", implements[AudioHandle](handle)},
		{capabilities.Edit, "edit", implements[EditHandle](handle)},
		{capabilities.Media || capabilities.DirectTextMedia, "media", implements[MediaHandle](handle)},
	}
	for _, check := range checks {
		if check.enabled && !check.valid {
			return fmt.Errorf("channel advertises %s without implementing its handle contract", check.name)
		}
	}
	if capabilities.DirectTextMedia && !capabilities.Media {
		return fmt.Errorf("channel advertises direct text/media without media capability")
	}
	return nil
}

func implements[T any](value any) bool {
	_, ok := value.(T)
	return ok
}

// ── Channel plugin constructor registry ──────────────────────────────────────
//
// Built-in channel extensions register a lightweight constructor (factory
// function) via init().  No plugin instances are created until
// extensions.RegisterConfigured() inspects the live config and calls the
// matching constructors.

var (
	channelCtorMu sync.RWMutex
	channelCtors  = map[string]func() ChannelPlugin{}
)

// RegisterChannelConstructor records a factory for the given kind.
// Called by each built-in extension's init() — only adds a function pointer,
// no plugin instances are created and no I/O occurs.
func RegisterChannelConstructor(kind string, ctor func() ChannelPlugin) {
	channelCtorMu.Lock()
	defer channelCtorMu.Unlock()
	channelCtors[kind] = ctor
}

// ChannelConstructors returns a snapshot of all registered constructors.
func ChannelConstructors() map[string]func() ChannelPlugin {
	channelCtorMu.RLock()
	defer channelCtorMu.RUnlock()
	out := make(map[string]func() ChannelPlugin, len(channelCtors))
	for k, v := range channelCtors {
		out[k] = v
	}
	return out
}

// ChannelConstructorsWithAliases returns the accepted configuration spellings
// for the channel constructors compiled into the current process.
func ChannelConstructorsWithAliases() map[string]func() ChannelPlugin {
	ctors := ChannelConstructors()
	if ctor, ok := ctors["nextcloud-talk"]; ok {
		if _, exists := ctors["nextcloud"]; !exists {
			ctors["nextcloud"] = ctor
		}
	}
	if ctor, ok := ctors["nextcloud"]; ok {
		if _, exists := ctors["nextcloud-talk"]; !exists {
			ctors["nextcloud-talk"] = ctor
		}
	}
	return ctors
}

// ChannelPlugin is the factory interface for an external channel integration.
//
// Built-in implementations register a constructor via
// sdk.RegisterChannelConstructor in their package init().  User-installed JS
// plugins can also declare a channel plugin by exporting a channelPlugin
// object in their manifest.
//
// Lifecycle for each configured channel instance:
//
//	plugin.Connect(ctx, channelID, cfg, onMessage) → Channel
//	channel.Send(ctx, text) for outbound
//	channel.Close() on shutdown
type ChannelPlugin interface {
	// ID returns the unique plugin identifier, e.g. "telegram" or "discord".
	ID() string

	// Type returns a human-readable name, e.g. "Telegram Bot".
	Type() string

	// ConfigSchema returns a JSON Schema object describing the configuration
	// fields required to set up a channel instance of this type.  This is
	// surfaced via config.schema.lookup and used by the setup wizard.
	ConfigSchema() map[string]any

	// Connect creates and starts a channel instance.  cfg is the per-channel
	// configuration map (token, webhook_url, etc.).  onMessage is called for
	// each inbound message.  The returned ChannelHandle must be closed on
	// daemon shutdown.
	Connect(ctx context.Context, channelID string, cfg map[string]any, onMessage func(InboundChannelMessage)) (ChannelHandle, error)
}

// ChannelHandle represents a running channel instance.
type ChannelHandle interface {
	// ID returns the channel instance identifier.
	ID() string

	// Send posts a text message from the agent to the channel.
	Send(ctx context.Context, text string) error

	// Close terminates the channel subscription and frees resources.
	Close()
}

// GatewayMethod is an additional gateway RPC method contributed by a channel plugin.
type GatewayMethod struct {
	// Method is the full method name, e.g. "telegram.send".
	Method string
	// Description is a human-readable description for documentation.
	Description string
	// Handle is called when the method is invoked.
	Handle func(ctx context.Context, params map[string]any) (map[string]any, error)
}

// ChannelPluginWithMethods is an optional extension of ChannelPlugin that allows
// a channel plugin to register additional gateway methods.
type ChannelPluginWithMethods interface {
	ChannelPlugin
	// GatewayMethods returns extra methods to register on the gateway.
	GatewayMethods() []GatewayMethod
}
