package main

import (
	"context"
	"maps"
	"slices"
	"strings"

	"metiq/internal/agent"
	"metiq/internal/gateway/methods"
)

func (s *onboardingService) verifyProvider(ctx context.Context, prepared *onboardingPrepared) *methods.SetupProviderCheckResult {
	result := &methods.SetupProviderCheckResult{Status: "passed", Revision: prepared.Revision}
	// Stable order, one attempt per provider using the first effective credential.
	// Fail without trying fallbacks, other credentials or substitute models.
	for _, id := range slices.Sorted(maps.Keys(prepared.Providers)) {
		if ctx.Err() != nil {
			result.Code = agent.SetupProbeFailureCode(ctx.Err())
			break
		}
		entry := prepared.Providers[id]
		if !entry.Enabled || strings.TrimSpace(entry.Model) == "" {
			result.Code = "unsupported"
			break
		}
		key := entry.APIKey
		if len(entry.APIKeys) > 0 {
			key = entry.APIKeys[0]
		}
		p, err := s.opts.BuildProviderProbe(entry.Model, agent.ProviderOverride{Model: entry.Model, BaseURL: entry.BaseURL, APIKey: key})
		if err != nil {
			result.Code = agent.SetupProbeFailureCode(err)
		} else {
			result.Code = agent.RunSetupProbe(ctx, p)
		}
		if result.Code != "" {
			break
		}
	}
	if len(prepared.Providers) == 0 {
		result.Code = "unsupported"
	}
	switch result.Code {
	case "":
	case "unsupported":
		result.Status = "unsupported"
	default:
		result.Status = "failed"
	}
	return result
}
