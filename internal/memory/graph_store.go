package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"metiq/internal/store/state"
)

// GraphStore is the internal authority contract. Public callers never construct
// its access or actor arguments from request data.
type GraphStore interface {
	ReadGraph(context.Context, GraphQuery, MemoryAccess) (GraphPage, error)
	ListRecords(context.Context, GraphRecordFilter, MemoryAccess) (GraphRecordPage, error)
	ApplyGraphMutation(context.Context, GraphMutation, GraphActor) (GraphReceipt, error)
	GraphStatus(context.Context) (GraphStatus, error)
}

type MemoryAccess struct {
	binding *AccessBinding
}
type GraphQuery struct {
	RootKind, RootID         string
	History, IncludeProposed bool
	LinkKinds                []LinkKind
	Depth                    int
	Records                  GraphRecordFilter
	countOmissions           bool // Agent-only: account for admitted entries observed at a traversal cap.
}
type GraphRecordFilter struct {
	Scopes          []string
	Types           []string
	Tags            []string
	AfterLineageID  string
	beforeLineageID string    // Exclusive SQLite selector work boundary.
	afterUpdatedAt  time.Time // Used only by the internal recent snapshot scan.
	recent          bool
	headKeys        bool // Internal cursor scan: identity and admission fields only.
	Limit           int
}
type GraphPage struct {
	Nodes             []GraphNodeView
	Edges             []GraphLinkView
	Truncated         bool
	Snapshot          *GraphReadSnapshot
	ObservedOmissions GraphOmittedCounts
}

// GraphOmittedCounts counts observed, admitted entries only. Traversal caps
// can hide additional entries even when the observed counts are small.
type GraphOmittedCounts struct {
	Nodes    int `json:"nodes"`
	Edges    int `json:"edges"`
	Evidence int `json:"evidence"`
}

type GraphNodeRef struct{ Kind, ID string }

type GraphNodeView struct {
	Ref             GraphNodeRef
	Record          MemoryRecord
	EntityType      EntityKind
	Label           string
	Detail          bool
	supportRecord   string
	supportEvidence []GraphEvidence
	supportAlias    graphAliasProof
}

type GraphLinkView struct {
	Source, Target    GraphNodeRef
	Kind              LinkKind
	Revision          MemoryLinkRevision
	EvidenceIDs       []string
	EvidenceCount     int
	admissionEvidence []GraphEvidence
	admissionLink     MemoryLink
	admissionAlias    graphAliasProof
}

type GraphRecordPage struct {
	Records    []MemoryRecord
	NextCursor string
	Truncated  bool
}
type GraphStatus struct {
	Authority         string                   `json:"authority"`
	Ready             bool                     `json:"ready"`
	Reason            string                   `json:"reason,omitempty"`
	SchemaVersion     int                      `json:"schema_version,omitempty"`
	MigrationState    string                   `json:"migration_state,omitempty"`
	ProjectionLag     int                      `json:"projection_lag"`
	SyncHealth        string                   `json:"sync_health,omitempty"`
	EnrichmentInvalid map[string]int           `json:"enrichment_invalid,omitempty"`
	EnrichmentHealth  string                   `json:"enrichment_health,omitempty"`
	Curation          GraphCurationDiagnostics `json:"curation,omitempty"`
	*MemoryGraphDiagnostics
}

type GraphUnavailableError struct{ Operation string }

func (e *GraphUnavailableError) Error() string { return e.Operation + ": graph operation unavailable" }

var (
	ErrGraphConflict  = errors.New("memory graph conflict")
	ErrGraphNotFound  = errors.New("memory graph target not found")
	ErrGraphInvalid   = errors.New("invalid memory graph mutation")
	ErrGraphForbidden = errors.New("memory graph mutation forbidden")
)

// GraphActor describes already-admitted internal work. A partition match is
// necessary but not a substitute for the external session/owner access gate.
type GraphActor struct {
	ID, PartitionKey string
	AgentID          string // Exact daemon-owned attribution for new versions.
	SessionID        string // Trusted source session for daemon producers, if any.
	Admin            bool
	ManualOperator   bool // Record edits carry this admitted operator's manual provenance.
	Now              time.Time
}

type memoryWriteActorKey struct{}

// WithMemoryWriteActor attaches an already-admitted actor and partition to
// legacy store calls whose signatures cannot carry an explicit GraphActor.
// Only trusted daemon or internal producer code may construct this context.
func WithMemoryWriteActor(ctx context.Context, actor GraphActor) context.Context {
	return context.WithValue(ctx, memoryWriteActorKey{}, actor)
}

func hasMemoryWriteActor(ctx context.Context) bool {
	_, ok := ctx.Value(memoryWriteActorKey{}).(GraphActor)
	return ok
}

func memoryWriteActor(ctx context.Context) (GraphActor, bool) {
	actor, ok := ctx.Value(memoryWriteActorKey{}).(GraphActor)
	actor.ID = graphID(actor.ID)
	if actor.Now.IsZero() {
		actor.Now = time.Now().UTC()
	}
	return actor, ok && actor.ID != "" && actor.PartitionKey != "" && actor.PartitionKey != QuarantinePartitionKey
}

func graphActorSourceSession(actor GraphActor) (string, error) {
	var parts []string
	encoded, ok := strings.CutPrefix(actor.PartitionKey, "mg1:")
	if !ok || json.Unmarshal([]byte(encoded), &parts) != nil || len(parts) < 2 {
		return "", ErrGraphForbidden
	}
	if parts[0] == MemoryRecordScopeSession || parts[0] == MemoryRecordScopeLocal {
		if len(parts) != 2 || parts[1] == "" || (actor.SessionID != "" && graphID(actor.SessionID) != parts[1]) {
			return "", ErrGraphForbidden
		}
		return parts[1], nil
	}
	return graphID(actor.SessionID), nil
}

// BindMemoryDocSource gives every sink of a legacy document the same source
// session. Without a daemon binding the v1 compatibility path is unchanged.
func BindMemoryDocSource(ctx context.Context, doc state.MemoryDoc) (state.MemoryDoc, error) {
	actor, ok := memoryWriteActor(ctx)
	if !ok {
		if hasMemoryWriteActor(ctx) {
			return state.MemoryDoc{}, ErrGraphForbidden
		}
		return doc, nil
	}
	session, err := graphActorSourceSession(actor)
	if err != nil {
		return state.MemoryDoc{}, err
	}
	doc.SessionID = session
	return doc, nil
}

type GraphMutation struct {
	Change GraphChange
	Work   []GraphWork
}

// GraphChange is closed to the memory package; a nil change enqueues work only.
type GraphChange interface{ graphChange() }

// PutGraphLink creates or advances a link. PreviousRevisionID is the expected
// head. Removal uses a new revision in state LinkRemoved.
type PutGraphLink struct {
	Link     MemoryLink
	Revision MemoryLinkRevision
}

func (PutGraphLink) graphChange() {}

// RemoveGraphLink inherits the body's fields from the expected head. A retry
// naming the returned terminal revision needs no new revision ID or timestamp.
type RemoveGraphLink struct {
	LinkID, ExpectedRevisionID, RevisionID string
	CreatedAt                              time.Time
}

func (RemoveGraphLink) graphChange() {}

type PutGraphMentions struct {
	Mentions    []MemoryMention
	Entity      *MemoryEntity
	Assignments []MentionAssignment
}

func (PutGraphMentions) graphChange() {}

type ResolveGraphAssignments struct {
	Decision EntityDecision
	// NewEntity is required by split and forbidden by merge and undo.
	NewEntity *MemoryEntity
}

func (ResolveGraphAssignments) graphChange() {}

// Record mutations operate within the trusted actor's partition.
type CreateGraphRecord struct{ Record MemoryRecord }

func (CreateGraphRecord) graphChange() {}

type ReviseGraphRecord struct {
	ExpectedRecordID string
	Patch            map[string]any
}

func (ReviseGraphRecord) graphChange() {}

type ForgetGraphRecord struct{ RecordID, Mode string }

func (ForgetGraphRecord) graphChange() {}

type ApplyGraphImport struct{ Envelope json.RawMessage }

func (ApplyGraphImport) graphChange() {}

type GraphWorkKind string

const (
	GraphWorkProjection GraphWorkKind = "projection"
	GraphWorkMarkdown   GraphWorkKind = "markdown"
	GraphWorkEnrichment GraphWorkKind = "enrichment"
	GraphWorkCuration   GraphWorkKind = "curation"
	GraphWorkSigner     GraphWorkKind = "signer"
)

type GraphWork struct {
	Kind      GraphWorkKind   `json:"kind"`
	Key       string          `json:"work_key"`
	Payload   json.RawMessage `json:"payload"`
	Refs      []GraphWorkRef  `json:"refs,omitempty"`
	DueAt     time.Time       `json:"due_at"`
	Attempts  int             `json:"attempts"`
	LastError string          `json:"last_error,omitempty"`
}

type GraphVisibility struct {
	record                *MemoryRecord
	validFrom, validUntil *time.Time
	PartitionKey          string
	RecordIDs             []string
	LineageIDs            []string
	State                 LinkState
}
type GraphObjectChange struct {
	Kind, ID      string
	Before, After *GraphVisibility
}
type GraphReceipt struct {
	Changed          []GraphObjectChange
	LineageForgotten bool // This mutation retired the target lineage head.
}
