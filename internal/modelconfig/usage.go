package modelconfig

// UsageAttempt contains authoritative accounting for one completed provider
// attempt. Nil counts and prices mean unknown; an explicit zero is valid.
type UsageAttempt struct {
	Ordinal             int    `json:"ordinal"`
	Failed              bool   `json:"failed,omitempty"`
	Model               string `json:"model,omitempty"`
	ProfileID           string `json:"profileId,omitempty"`
	PricingRevision     string `json:"pricingRevision,omitempty"`
	Currency            string `json:"currency,omitempty"`
	CostMicros          *int64 `json:"costMicros,omitempty"`
	InputTokens         *int64 `json:"inputTokens,omitempty"`
	OutputTokens        *int64 `json:"outputTokens,omitempty"`
	CacheReadTokens     *int64 `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens *int64 `json:"cacheCreationTokens,omitempty"`
}
