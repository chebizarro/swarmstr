package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const curationActor = "system:curation"
const curationRecordLimit = 100
const curationProposalLimit = 20
const curationDiagnosticsKey = "diagnostics"

type GraphCurationDiagnostics struct {
	Disabled         bool `json:"disabled,omitempty"`
	Runs             int  `json:"runs"`
	TruncatedRuns    int  `json:"truncated_runs"`
	DroppedProposals int  `json:"dropped_proposals"`
}

type curationSubject struct{ Partition, Subject string }

type curationStore interface {
	graphCurationDisabled() bool
	curationWakeup() <-chan struct{}
	// A nil pair drains one durable subject; an explicit pair does not consume queued work.
	curate(context.Context, time.Time, []string) (ran bool, added int, err error)
}

func StartGraphCuration(ctx context.Context, store Store) func() {
	s, ok := graphAuthority(store).(curationStore)
	if !ok || s.graphCurationDisabled() {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	wake := s.curationWakeup()
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			ran, _, err := s.curate(ctx, time.Now(), nil)
			if err != nil && ctx.Err() == nil {
				log.Printf("memory graph curation: %v", err)
			}
			if ran && err == nil {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
		}
	}()
	return func() { cancel(); <-done }
}

func firstCurationSource(c Claim, live map[string]MemoryRecord) (r MemoryRecord) {
	for _, id := range c.SourceIDs {
		if candidate, ok := live[id]; ok && (r.ID == "" || id < r.ID) {
			r = candidate
		}
	}
	return r
}

func curationProposals(views []curationClaimView, live map[string]MemoryRecord, now time.Time) ([]PutGraphLink, int) {
	var proposals []PutGraphLink
	dropped := 0
	seen := map[string]bool{}
	for i, a := range views {
		for _, b := range views[i+1:] {
			severity := contradictionSeverity(a, b)
			if severity == 0 {
				continue
			}
			src, dst := firstCurationSource(a.claim, live), firstCurationSource(b.claim, live)
			if src.ID == "" || dst.ID == "" || src.LineageID == dst.LineageID || src.PartitionKey != dst.PartitionKey || src.Subject != dst.Subject {
				continue
			}
			if src.LineageID > dst.LineageID {
				src, dst = dst, src
			}
			// Local proposal identity includes the precise evidence versions.
			// The sync reducer separately applies the merged portable suppression key.
			key := StableMemoryRecordID("curation", src.LineageID, dst.LineageID, src.ID, dst.ID)
			if seen[key] {
				continue
			}
			seen[key] = true
			if len(proposals) == curationProposalLimit {
				dropped++
				continue
			}
			id := "curation:" + key
			rev := id + ":proposal"
			proposals = append(proposals, PutGraphLink{
				Link: MemoryLink{LinkID: id, HeadRevisionID: rev, PartitionKey: src.PartitionKey, Kind: LinkContradicts, SrcLineageID: src.LineageID, DstLineageID: dst.LineageID, Producer: curationActor, AssertionKey: key},
				Revision: MemoryLinkRevision{LinkID: id, RevisionID: rev, State: LinkProposed, Confidence: severity, CreatedAt: now,
					Provenance: GraphProvenance{SourceClass: GraphSourceCuration, ActorID: curationActor, AssertionKey: key, Evidence: []GraphEvidence{{RecordID: src.ID, Role: EvidenceSource}, {RecordID: dst.ID, Role: EvidenceTarget}}},
					Taint:      MemoryTaint{ExternalTool: src.Taint.ExternalTool || dst.Taint.ExternalTool, Network: src.Taint.Network || dst.Taint.Network}},
			})
		}
	}
	return proposals, dropped
}

// ImportCurationReviews is explicit offline maintenance. Only a pending
// contradiction with exactly two structured memory references can name a
// pair. Neither the artifact's prose nor its decision supplies evidence.
func ImportCurationReviews(ctx context.Context, store GraphStore, dir string) (added, skipped int, err error) {
	s, ok := store.(curationStore)
	if !ok {
		return 0, 0, errors.New("curation authority unavailable")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return
		}
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(dir, entry.Name()))
		if readErr != nil {
			return added, skipped, readErr
		}
		var review ReviewArtifact
		if err := json.Unmarshal(raw, &review); err != nil {
			return added, skipped, fmt.Errorf("invalid curation review %s: %w", entry.Name(), err)
		}
		if review.Type != ReviewTypeContradiction || review.Status != ReviewStatusPending || len(review.Candidates) != 2 ||
			review.Candidates[0].MemoryID == "" || review.Candidates[1].MemoryID == "" || review.Candidates[0].MemoryID == review.Candidates[1].MemoryID {
			skipped++
			continue
		}
		_, n, runErr := s.curate(ctx, time.Now(), []string{review.Candidates[0].MemoryID, review.Candidates[1].MemoryID})
		if runErr != nil {
			return added, skipped, runErr
		}
		if n == 0 {
			skipped++
		}
		added += n
	}
	return
}

func (d *GraphCurationDiagnostics) add(truncated bool, dropped int) {
	d.Runs++
	if truncated {
		d.TruncatedRuns++
	}
	d.DroppedProposals += dropped
}

func runCuration(records []MemoryRecord, now time.Time, put func(PutGraphLink) error) (bool, int, error) {
	truncated := len(records) > curationRecordLimit
	if truncated {
		records = records[:curationRecordLimit]
	}
	slices.SortFunc(records, func(a, b MemoryRecord) int { return strings.Compare(a.ID, b.ID) })
	views := make([]curationClaimView, 0, len(records))
	live := make(map[string]MemoryRecord, len(records))
	for _, r := range records {
		live[r.ID] = r
		views = append(views, viewCurationClaim(Claim{ID: r.ID, Text: r.Text, SourceIDs: []string{r.ID}}))
	}
	proposals, dropped := curationProposals(views, live, now)
	for _, p := range proposals {
		if err := put(p); err != nil {
			return truncated, dropped, err
		}
	}
	return truncated, dropped, nil
}
