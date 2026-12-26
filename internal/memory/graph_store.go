package memory

import (
	"context"
	"encoding/json"
	"errors"
	"time"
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
	PartitionKey string
}
type GraphQuery struct {
	RootKind, RootID         string
	History, IncludeProposed bool
	LinkKinds                []LinkKind
	Depth                    int
	Records                  GraphRecordFilter
}
type GraphRecordFilter struct {
	Scopes         []string
	Types          []string
	Tags           []string
	AfterLineageID string
	Limit          int
}
type GraphPage struct {
	Records    []MemoryRecord
	Links      []GraphLinkView
	Entities   []MemoryEntity
	Mentions   []MemoryMention
	NextCursor string
	Truncated  bool
}
type GraphLinkView struct {
	Link     MemoryLink
	Revision MemoryLinkRevision
}

type GraphRecordPage struct {
	Records    []MemoryRecord
	NextCursor string
	Truncated  bool
}
type GraphStatus struct {
	Authority                    string
	SchemaVersion                int
	MigrationState               string
	ProjectionLag                int
	SyncHealth, EnrichmentHealth string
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
	Admin            bool
	Now              time.Time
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

// These variants are reserved in the interface; their executor is landed by
// MG1.3 (record writes) and MG6.4 (import). They must fail closed until then.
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
	Kind      GraphWorkKind
	Key       string
	Payload   json.RawMessage
	DueAt     time.Time
	Attempts  int
	LastError string
}

type GraphVisibility struct {
	PartitionKey string
	RecordIDs    []string
	LineageIDs   []string
	State        LinkState
}
type GraphObjectChange struct {
	Kind, ID      string
	Before, After *GraphVisibility
}
type GraphReceipt struct {
	Changed []GraphObjectChange
}
