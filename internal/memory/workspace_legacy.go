package memory

import (
	"strings"

	"metiq/internal/workspace"
)

// LegacyWorkspaceBinding pairs a configured slot with its registered ID. A
// snapshot may omit IDs for dry-run or not-yet-minted slots. In an applying
// migration, Resolve the matched slot before building its partition key.
type LegacyWorkspaceBinding struct {
	Workspace workspace.ConfiguredMemoryWorkspace
	ID        string
}

type LegacyWorkspaceQuarantineReason string

const (
	LegacyWorkspaceUnmatched LegacyWorkspaceQuarantineReason = "workspace_unmatched"
	LegacyWorkspaceAmbiguous LegacyWorkspaceQuarantineReason = "workspace_ambiguous"
)

// BindLegacyWorkspace resolves only the legacy path keyword. Paths were stored
// lowercased, so compare configured spellings without regard to case, without
// consulting the current filesystem. Multiple distinct path claims or matches
// are ambiguous. Owner and agent admission remain separate migration checks.
func BindLegacyWorkspace(keywords []string, configured []LegacyWorkspaceBinding) (LegacyWorkspaceBinding, LegacyWorkspaceQuarantineReason) {
	var claimed string
	for _, kw := range keywords {
		path, ok := strings.CutPrefix(strings.TrimSpace(kw), memoryScopeWorkspaceKeyword)
		if !ok {
			continue
		}
		if path == "" || (claimed != "" && !strings.EqualFold(claimed, path)) {
			return LegacyWorkspaceBinding{}, LegacyWorkspaceAmbiguous
		}
		claimed = path
	}
	if claimed == "" {
		return LegacyWorkspaceBinding{}, LegacyWorkspaceUnmatched
	}
	var match LegacyWorkspaceBinding
	found := false
	for _, candidate := range configured {
		if !strings.EqualFold(strings.TrimSpace(candidate.Workspace.Path), claimed) {
			continue
		}
		if found {
			return LegacyWorkspaceBinding{}, LegacyWorkspaceAmbiguous
		}
		match, found = candidate, true
	}
	if !found {
		return LegacyWorkspaceBinding{}, LegacyWorkspaceUnmatched
	}
	return match, ""
}
