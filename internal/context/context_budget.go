package context

import "math"

// ContextBudget describes the limits of one model request. FixedInputTokens
// accounts for prompt material and tools outside the conversation projection.
// SummaryOverheadTokens applies only when planning a summarizer request.
type ContextBudget struct {
	WindowTokens          int
	OutputReserveTokens   int
	FixedInputTokens      int
	SummaryOverheadTokens int
	// InputFraction leaves headroom for token-estimate error. Zero means 1.
	InputFraction float64
	// EstimateScale corrects raw heuristic counts; zero means uncalibrated.
	EstimateScale float64
}

func (b ContextBudget) InputLimit() int {
	fraction := b.InputFraction
	if !(fraction > 0 && fraction <= 1) {
		fraction = 1
	}
	return AvailableTokens(b.WindowTokens, max(0, b.OutputReserveTokens), fraction, 0)
}

func (b ContextBudget) ConversationLimit() int {
	return max(0, b.InputLimit()-max(0, b.FixedInputTokens))
}

func (b ContextBudget) SummaryChunkLimit() int {
	return max(0, b.ConversationLimit()-max(0, b.SummaryOverheadTokens))
}

func (b ContextBudget) ScaleEstimate(tokens int) int {
	if b.EstimateScale <= 0 {
		return tokens
	}
	return int(math.Ceil(float64(tokens) * b.EstimateScale))
}

func (b ContextBudget) RawConversationLimit() int {
	if b.EstimateScale <= 0 {
		return b.ConversationLimit()
	}
	return int(float64(b.ConversationLimit()) / b.EstimateScale)
}

func (b ContextBudget) NeedsCompaction(conversationTokens int) bool {
	return b.WindowTokens > 0 && max(0, b.FixedInputTokens)+conversationTokens > b.InputLimit()
}
