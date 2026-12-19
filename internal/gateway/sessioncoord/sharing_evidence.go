package sessioncoord

import (
	"context"
	"strings"
)

type SessionMemberEvidence struct {
	IdentityID   string `json:"identityId"`
	AddedBy      string `json:"addedBy,omitempty"`
	AddedByState string `json:"addedByState,omitempty"`
	AddedAt      int64  `json:"addedAt"`
}

type MembersListEvidenceResult struct {
	SessionKey          string                  `json:"sessionKey"`
	Owner               *Identity               `json:"owner,omitempty"`
	Members             []SessionMemberEvidence `json:"members"`
	Identities          []Identity              `json:"identities"`
	Role                string                  `json:"role"`
	AllowedVisibilities []string                `json:"allowedVisibilities"`
}

// MembersEvidence applies the same manager check as Members. Synthetic roles
// are not evidence of which operator performed a membership grant.
func (s *Service) MembersEvidence(ctx context.Context, key, agentID string, actor Actor) (MembersListEvidenceResult, error) {
	aggregate, err := s.members(ctx, key, agentID, actor)
	if err != nil {
		return MembersListEvidenceResult{}, err
	}
	members := make([]SessionMemberEvidence, 0, len(aggregate.Members))
	for _, member := range aggregate.Members {
		row := SessionMemberEvidence{IdentityID: member.IdentityID, AddedAt: max(0, member.AddedAt)}
		switch by := strings.TrimSpace(member.AddedBy); by {
		case "", "operator.admin", "local-operator":
			row.AddedByState = "unknown"
		default:
			row.AddedBy = by
		}
		members = append(members, row)
	}
	return MembersListEvidenceResult{SessionKey: aggregate.SessionKey, Owner: aggregate.Owner, Members: members, Identities: aggregate.Identities, Role: aggregate.Role, AllowedVisibilities: aggregate.AllowedVisibilities}, nil
}
