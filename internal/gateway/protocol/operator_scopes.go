package protocol

// OperatorScopeAllows applies the gateway scope implications. Admin is a
// separate scope, not a wildcard for every operator capability.
func OperatorScopeAllows(required string, scopes []string) bool {
	for _, scope := range scopes {
		if scope == required || (required == MethodScopeOperatorRead && scope == MethodScopeOperatorWrite) || (required == MethodScopeOperatorSessionsRead && (scope == MethodScopeOperatorRead || scope == MethodScopeOperatorWrite)) {
			return true
		}
	}
	return false
}
