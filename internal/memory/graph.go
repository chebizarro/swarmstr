package memory

import "time"

type LinkKind string

const (
	LinkSupersedes  LinkKind = "supersedes"
	LinkDerivedFrom LinkKind = "derived_from"
	LinkRelatedTo   LinkKind = "related_to"
	LinkSupports    LinkKind = "supports"
	LinkRefines     LinkKind = "refines"
	LinkPartOf      LinkKind = "part_of"
	LinkCausedBy    LinkKind = "caused_by"
	LinkContradicts LinkKind = "contradicts"
	LinkMentions    LinkKind = "mentions" // Read projection only.
)

func (k LinkKind) Valid() bool {
	switch k {
	case LinkSupersedes, LinkDerivedFrom, LinkRelatedTo, LinkSupports, LinkRefines, LinkPartOf, LinkCausedBy, LinkContradicts, LinkMentions:
		return true
	}
	return false
}

type LinkState string

const (
	LinkProposed LinkState = "proposed"
	LinkActive   LinkState = "active"
	LinkRejected LinkState = "rejected"
	LinkRemoved  LinkState = "removed"
)

func (s LinkState) Valid() bool {
	switch s {
	case LinkProposed, LinkActive, LinkRejected, LinkRemoved:
		return true
	}
	return false
}

type GraphSourceClass string

const (
	GraphSourceOperator   GraphSourceClass = "operator"
	GraphSourceAgent      GraphSourceClass = "agent"
	GraphSourceLineage    GraphSourceClass = "lineage"
	GraphSourceReflection GraphSourceClass = "reflection"
	GraphSourcePromotion  GraphSourceClass = "promotion"
	GraphSourceCuration   GraphSourceClass = "curation"
	GraphSourceModel      GraphSourceClass = "model"
	GraphSourceLegacy     GraphSourceClass = "legacy"
)

func (s GraphSourceClass) Valid() bool {
	switch s {
	case GraphSourceOperator, GraphSourceAgent, GraphSourceLineage, GraphSourceReflection, GraphSourcePromotion, GraphSourceCuration, GraphSourceModel, GraphSourceLegacy:
		return true
	}
	return false
}

type EvidenceRole string

const (
	EvidenceSource  EvidenceRole = "source"
	EvidenceTarget  EvidenceRole = "target"
	EvidenceSupport EvidenceRole = "support"
)

func (r EvidenceRole) Valid() bool {
	return r == EvidenceSource || r == EvidenceTarget || r == EvidenceSupport
}

type GraphEvidence struct {
	RecordID string       `json:"record_id"`
	Role     EvidenceRole `json:"role"`
}

type GraphProvenance struct {
	SourceClass  GraphSourceClass `json:"source_class"`
	ActorID      string           `json:"actor_id"`
	Model        string           `json:"model,omitempty"`
	Provider     string           `json:"provider,omitempty"`
	ModelVersion string           `json:"model_version,omitempty"`
	AssertionKey string           `json:"assertion_key,omitempty"`
	Evidence     []GraphEvidence  `json:"evidence,omitempty"`
}

type MemoryLineage struct {
	ID           string     `json:"id"`
	PartitionKey string     `json:"partition_key"`
	HeadRecordID string     `json:"head_record_id,omitempty"`
	Pinned       bool       `json:"pinned"`
	PinnedAt     *time.Time `json:"pinned_at,omitempty"`
	PinnedBy     string     `json:"pinned_by,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	RetiredAt    *time.Time `json:"retired_at,omitempty"`
}

// MemoryLink is a stored lineage-to-lineage assertion. A mentions edge is
// projected from MemoryMention and MentionAssignment, never stored here.
type MemoryLink struct {
	LinkID         string   `json:"link_id"`
	PartitionKey   string   `json:"partition_key"`
	Kind           LinkKind `json:"kind"`
	SrcLineageID   string   `json:"src_lineage_id"`
	DstLineageID   string   `json:"dst_lineage_id"`
	Producer       string   `json:"producer"`
	AssertionKey   string   `json:"assertion_key"`
	HeadRevisionID string   `json:"head_revision_id"`
}

type MemoryLinkRevision struct {
	RevisionID         string          `json:"revision_id"`
	LinkID             string          `json:"link_id"`
	PreviousRevisionID string          `json:"previous_revision_id,omitempty"`
	State              LinkState       `json:"state"`
	Confidence         float64         `json:"confidence"`
	CreatedAt          time.Time       `json:"created_at"`
	ValidFrom          *time.Time      `json:"valid_from,omitempty"`
	ValidUntil         *time.Time      `json:"valid_until,omitempty"`
	Provenance         GraphProvenance `json:"provenance"`
	Taint              MemoryTaint     `json:"taint"`
}

type EntityKind string

const (
	EntityPerson       EntityKind = "person"
	EntityOrganization EntityKind = "organization"
	EntityProject      EntityKind = "project"
	EntityTool         EntityKind = "tool"
	EntityPlace        EntityKind = "place"
	EntityConcept      EntityKind = "concept"
	EntityOther        EntityKind = "other"
)

func (k EntityKind) Valid() bool {
	switch k {
	case EntityPerson, EntityOrganization, EntityProject, EntityTool, EntityPlace, EntityConcept, EntityOther:
		return true
	}
	return false
}

type MemoryEntity struct {
	ID           string          `json:"id"`
	Kind         EntityKind      `json:"kind"`
	PartitionKey string          `json:"partition_key"`
	CreatedAt    time.Time       `json:"created_at"`
	Provenance   GraphProvenance `json:"provenance"`
}

type EntityAlias struct {
	EntityID        string `json:"entity_id"`
	MentionID       string `json:"mention_id"`
	NormalizedLabel string `json:"normalized_label"`
	DisplayLabel    string `json:"display_label"`
}

type MemoryMention struct {
	ID               string          `json:"id"`
	RecordID         string          `json:"record_id"`
	Kind             EntityKind      `json:"kind"`
	Label            string          `json:"label"`
	NormalizedLabel  string          `json:"normalized_label"`
	ByteStart        int             `json:"byte_start"`
	ByteEnd          int             `json:"byte_end"`
	Confidence       float64         `json:"confidence"`
	Provenance       GraphProvenance `json:"provenance"`
	HeadAssignmentID string          `json:"head_assignment_id,omitempty"`
}

type MentionAssignment struct {
	RevisionID         string          `json:"revision_id"`
	MentionID          string          `json:"mention_id"`
	PreviousRevisionID string          `json:"previous_revision_id,omitempty"`
	EntityID           string          `json:"entity_id,omitempty"` // Empty means unresolved.
	DecisionID         string          `json:"decision_id,omitempty"`
	CreatedAt          time.Time       `json:"created_at"`
	Provenance         GraphProvenance `json:"provenance"`
}

type EntityDecisionOperation string

const (
	EntityMerge EntityDecisionOperation = "merge"
	EntitySplit EntityDecisionOperation = "split"
	EntityUndo  EntityDecisionOperation = "undo"
)

func (op EntityDecisionOperation) Valid() bool {
	return op == EntityMerge || op == EntitySplit || op == EntityUndo
}

type MentionAssignmentChange struct {
	Before MentionAssignment `json:"before"`
	After  MentionAssignment `json:"after"`
}

type EntityDecision struct {
	ID           string                    `json:"id"`
	PartitionKey string                    `json:"partition_key"`
	Operation    EntityDecisionOperation   `json:"operation"`
	InverseOf    string                    `json:"inverse_of,omitempty"`
	CreatedAt    time.Time                 `json:"created_at"`
	Provenance   GraphProvenance           `json:"provenance"`
	Changes      []MentionAssignmentChange `json:"changes"`
}
