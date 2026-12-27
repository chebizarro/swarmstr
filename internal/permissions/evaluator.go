package permissions

import "metiq/internal/policy/precedence"

type EvaluationRule = precedence.EvaluationRule
type EvaluationResult = precedence.EvaluationResult

func ResolveEvaluation(defaultBehavior Behavior, rules []EvaluationRule) EvaluationResult {
	return precedence.ResolveEvaluation(defaultBehavior, rules)
}
