package modelconfig

// ProviderPromptCacheConfig holds provider-level prompt-cache behavior knobs.
// Enabled nil means provider default/auto; Backend selects an OpenAI-compatible
// prefix-cache backend such as "llama_server" or "vllm"; DynamicContextPlacement
// selects where per-turn dynamic context is placed once prompt assembly becomes
// cache-aware.
type ProviderPromptCacheConfig struct {
	Enabled                 *bool  `json:"enabled,omitempty"`
	Backend                 string `json:"backend,omitempty"`
	DynamicContextPlacement string `json:"dynamic_context_placement,omitempty"`
}
