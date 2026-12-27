package agent

import (
	"context"
	"slices"
	"sync"

	"metiq/internal/modelconfig"
)

type usageRecorderKey struct{}

// UsageRecorder belongs to the outer turn and buffers settled provider calls
// only. It does not subscribe to cumulative RuntimeEventUsage updates.
type UsageRecorder struct {
	mu       sync.Mutex
	ordinal  int
	attempts []modelconfig.UsageAttempt
}

func WithUsageRecorder(ctx context.Context, recorder *UsageRecorder) context.Context {
	return context.WithValue(ctx, usageRecorderKey{}, recorder)
}

func (r *UsageRecorder) Attempts() []modelconfig.UsageAttempt {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.attempts)
}

func usageRecorder(ctx context.Context) *UsageRecorder {
	r, _ := ctx.Value(usageRecorderKey{}).(*UsageRecorder)
	return r
}

func (r *UsageRecorder) count() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.attempts)
}

func (r *UsageRecorder) record(usage TurnUsage, details *modelconfig.UsageAttempt, err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ordinal := r.ordinal
	r.ordinal++
	attempt := modelconfig.UsageAttempt{}
	if details != nil {
		attempt = *details
	} else {
		// The legacy counters do not distinguish absent from confirmed zero.
		attempt.InputTokens = knownPositive(usage.InputTokens)
		attempt.OutputTokens = knownPositive(usage.OutputTokens)
		attempt.CacheReadTokens = knownPositive(usage.CacheReadTokens)
		attempt.CacheCreationTokens = knownPositive(usage.CacheCreationTokens)
	}
	if attempt.InputTokens == nil && attempt.OutputTokens == nil && attempt.CacheReadTokens == nil && attempt.CacheCreationTokens == nil && attempt.CostMicros == nil {
		return
	}
	attempt.Ordinal, attempt.Failed = ordinal, err != nil
	r.attempts = append(r.attempts, attempt)
}

func knownPositive(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return &n
}

func reportedCount(n int64, present bool) *int64 {
	if !present || n < 0 {
		return nil
	}
	return &n
}

func recordChatUsage(ctx context.Context, response *LLMResponse, err error) {
	if response == nil {
		usageRecorder(ctx).record(TurnUsage{}, nil, err)
		return
	}
	usageRecorder(ctx).record(providerUsageToTurnUsage(response.Usage), response.Accounting, err)
}

// CaptureRuntimeUsage bridges runtimes that report only a terminal aggregate.
// Skip that aggregate if the underlying provider already recorded its calls.
func CaptureRuntimeUsage(ctx context.Context, run func() (TurnResult, error)) (TurnResult, error) {
	r := usageRecorder(ctx)
	if r == nil {
		return run()
	}
	before := r.count()
	result, err := run()
	if r.count() == before {
		meta, _ := BuildTurnResultMetadata(result, err)
		r.record(meta.Usage, result.Accounting, err)
	}
	return result, err
}
