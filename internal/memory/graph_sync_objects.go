package memory

import (
	"context"
	"errors"
	"slices"
	"strings"

	"fiatjaf.com/nostr"
	cascadia "git.sharegap.net/cascadia/cascadia-go"
	"github.com/google/uuid"
)

type MemorySpace struct{ Agent, Owner nostr.PubKey }

func (s MemorySpace) key() string { return s.Agent.Hex() + ":" + s.Owner.Hex() }
func (s MemorySpace) valid() bool { return s.Agent != (nostr.PubKey{}) && s.Owner != (nostr.PubKey{}) }

type SyncObject struct {
	Space       string `json:"space"`
	Kind        string `json:"kind"`
	ObjectID    string `json:"object_id"`
	LocalID     string `json:"local_id"`
	Address     string `json:"address,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// Supply exactly one direction. An address is bound only to a known wire
// object after derivation; a concurrent writer cannot replace a cached address.
type SyncObjectRequest struct {
	Space                                         MemorySpace
	Kind, LocalID, ObjectID, Address, WorkspaceID string
}

type SyncObjectStore interface {
	MapSyncObject(context.Context, SyncObjectRequest) (SyncObject, error)
	lookupSyncObject(context.Context, SyncObjectRequest) (SyncObject, bool, error)
	lookupSyncPublication(context.Context, string, string) (syncPublication, bool, error)
	rememberSyncPublication(context.Context, syncPublication) (syncPublication, error)
}

func syncUUID(s string) bool {
	v, err := uuid.Parse(s)
	return err == nil && v != uuid.Nil && v.String() == s
}

func syncHex(s string) bool {
	return len(s) == 64 && strings.IndexFunc(s, func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) < 0
}

func syncObjectKind(kind string) bool {
	switch kind {
	case "version", "lineage", "entity", "mention", "assignment", "link", "entity_decision", "core", "operation":
		return true
	}
	return false
}

func (q SyncObjectRequest) valid() bool {
	return q.Space.valid() && syncObjectKind(q.Kind) &&
		(q.WorkspaceID == "" || q.Kind == "lineage" && q.ObjectID != "" && syncUUID(q.WorkspaceID)) &&
		((q.LocalID != "" && q.ObjectID == "" && q.Address == "" && validGraphDiskID(q.LocalID)) ||
			(q.LocalID == "" && syncUUID(q.ObjectID) && (q.Address == "" || (q.Kind == "lineage" || q.Kind == "core") && syncHex(q.Address))))
}

func (q SyncObjectRequest) matches(m SyncObject) bool {
	return q.Space.key() == m.Space && q.Kind == m.Kind &&
		(q.LocalID != "" && !m.Revoked && q.LocalID == m.LocalID || q.ObjectID != "" && q.ObjectID == m.ObjectID)
}

func (q SyncObjectRequest) resolve(m SyncObject) (SyncObject, error) {
	if m.Revoked {
		return SyncObject{}, ErrSyncIneligible
	}
	if m.ObjectID == "" {
		m = SyncObject{Space: q.Space.key(), Kind: q.Kind, ObjectID: q.ObjectID, LocalID: q.LocalID}
		if q.LocalID != "" {
			id, err := uuid.NewRandom()
			if err != nil {
				return SyncObject{}, err
			}
			m.ObjectID = id.String()
		} else {
			m.LocalID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("metiq-memory:"+m.Space+":"+m.Kind+":"+m.ObjectID)).String()
		}
	}
	if q.Address != "" {
		if m.Address != "" && m.Address != q.Address {
			return SyncObject{}, errors.New("conflicting memory object address")
		}
		m.Address = q.Address
	}
	if q.WorkspaceID != "" {
		if m.WorkspaceID != "" && m.WorkspaceID != q.WorkspaceID {
			return SyncObject{}, errors.New("conflicting portable lineage partition")
		}
		m.WorkspaceID = q.WorkspaceID
	}
	return m, nil
}

func validateSyncObjects(objects []SyncObject) bool {
	wire, local := map[[3]string]bool{}, map[[3]string]bool{}
	for _, m := range objects {
		parts := strings.Split(m.Space, ":")
		w, l := [3]string{m.Space, m.Kind, m.ObjectID}, [3]string{m.Space, m.Kind, m.LocalID}
		if len(parts) != 2 || !syncHex(parts[0]) || !syncHex(parts[1]) || !syncObjectKind(m.Kind) || !syncUUID(m.ObjectID) ||
			!validGraphDiskID(m.LocalID) || m.WorkspaceID != "" && (m.Kind != "lineage" || !syncUUID(m.WorkspaceID)) || wire[w] || !m.Revoked && local[l] || m.Address != "" && (!syncHex(m.Address) || m.Kind != "lineage" && m.Kind != "core") {
			return false
		}
		wire[w] = true
		if !m.Revoked {
			local[l] = true
		}
	}
	return true
}

func findSyncObject(q SyncObjectRequest, objects []SyncObject) int {
	return slices.IndexFunc(objects, q.matches)
}

// A local operation is immutable. Keep the signed event with its mapping
// before returning it to the publisher, so retry and restart reuse its ID.
type syncPublication struct {
	Space       string      `json:"space"`
	OperationID string      `json:"operation_id"`
	Digest      string      `json:"digest"`
	Event       nostr.Event `json:"event"`
}

func (p syncPublication) valid() bool {
	parts := strings.Split(p.Space, ":")
	return len(parts) == 2 && p.Event.PubKey.Hex() == parts[0] && syncHex(parts[1]) && syncUUID(p.OperationID) &&
		syncHex(p.Digest) && p.Event.Kind == cascadia.NIP78_APP_DATA_REGULAR && p.Event.CheckID() && p.Event.VerifySignature()
}
