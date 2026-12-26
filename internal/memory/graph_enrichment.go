package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

const enrichmentActor = "system:graph-enrichment"
const enrichmentTextBytes = 4096

const (
	enrichPending = ""
	enrichInvalid = "invalid"
	enrichFailed  = "failed"
	enrichDone    = "done"
)

type enrichmentJob struct {
	Version            string                `json:"version"`
	Updated            int64                 `json:"updated"`
	Status             string                `json:"status,omitempty"`
	Extract            *enrichmentExtraction `json:"extract,omitempty"`
	Resolve            *enrichmentResolution `json:"resolve,omitempty"`
	ExtractionAttempts int                   `json:"extraction_attempts,omitempty"`
	ResolutionAttempts int                   `json:"resolution_attempts,omitempty"`
}

type enrichmentStore interface {
	enrichmentWakeup() <-chan struct{}
	seedEnrichment(context.Context) error
	nextEnrichment(context.Context, time.Time) (GraphWork, time.Time, error)
	enrichmentInput(context.Context, string, time.Time, ...string) (enrichmentInput, error)
	updateEnrichment(context.Context, GraphWork, *GraphWork, *enrichmentCommit) error
	retryInvalidEnrichment(context.Context, string, time.Time) (bool, error)
}

type enrichmentCommit struct {
	now           time.Time
	input         enrichmentInput
	changes       []GraphChange
	targets       []string
	checkDispatch func(enrichmentInput) bool
}

type enrichmentInput struct {
	source  MemoryRecord
	records []MemoryRecord
	aliases []enrichmentAlias
	vectors map[string]float64 // existing embeddings only; never sends a third request
}

type enrichmentAlias struct {
	EntityID, RecordID, MentionID, Label, Snippet string
	Kind                                          EntityKind
}

type enrichmentModel interface {
	completeEnrichment(context.Context, string, any) (string, error)
}

func enrichmentEligible(r MemoryRecord, now time.Time) bool {
	return enrichmentProvenanceEligible(r) && r.DeletedAt == nil &&
		(r.ValidFrom.IsZero() || !r.ValidFrom.After(now)) &&
		(r.ValidUntil == nil || r.ValidUntil.After(now))
}

func enrichmentProvenanceEligible(r MemoryRecord) bool {
	if r.ID == "" || r.LineageID == "" || r.PartitionKey == QuarantinePartitionKey || r.PartitionKey == "" ||
		!IsMemoryPromotionEligible(r) || strings.TrimSpace(r.Text) == "" || r.Source.Kind == "memory_sync" || r.Source.NostrEventID != "" {
		return false
	}
	switch r.Scope {
	case MemoryRecordScopeUser, MemoryRecordScopeAgent, MemoryRecordScopeProject, MemoryRecordScopeTeam:
	default:
		return false
	}
	return strings.HasPrefix(r.PartitionKey, `mg1:["`+string(r.Scope)+`",`)
}

func newEnrichmentJob(r MemoryRecord, now time.Time) GraphWork {
	w := GraphWork{Kind: GraphWorkEnrichment, Key: r.LineageID, Refs: []GraphWorkRef{{"lineage", r.LineageID}, {"record", r.ID}}, DueAt: graphTime(now)}
	return withEnrichmentJob(w, enrichmentJob{Version: r.ID, Updated: r.UpdatedAt.UnixMilli()})
}

func withEnrichmentJob(w GraphWork, j enrichmentJob) GraphWork {
	w.Payload, _ = json.Marshal(j)
	return w
}

func decodeEnrichmentJob(w GraphWork) (enrichmentJob, error) {
	var j enrichmentJob
	err := json.Unmarshal(w.Payload, &j)
	if err == nil && (j.Version == "" || w.Key == "") {
		err = errors.New("invalid enrichment work identity")
	}
	return j, err
}

// StartGraphEnrichment starts one daemon-wide worker. Absent or disabled
// providers never read evidence, or invoke a runtime.
func StartGraphEnrichment(ctx context.Context, store Store, model *GraphEnrichmentProvider, calls int) func() {
	s, ok := authorityEnrichmentStore(store)
	if !ok || model == nil || calls < 1 || calls > 120 {
		return func() {}
	}
	return startEnrichment(ctx, s, model, calls, time.Now)
}

func authorityEnrichmentStore(store Store) (enrichmentStore, bool) {
	if h, ok := store.(*HybridIndex); ok {
		s, ok := h.authority.(enrichmentStore)
		return s, ok
	}
	s, ok := store.(enrichmentStore)
	return s, ok
}

// RetryInvalidGraphEnrichment requeues only an explicitly selected invalid
// current version. The caller must authorize the admin operation first.
func RetryInvalidGraphEnrichment(ctx context.Context, store Store, version string) (bool, error) {
	s, ok := authorityEnrichmentStore(store)
	if !ok {
		return false, &GraphUnavailableError{Operation: "memory.enrichment.retry"}
	}
	return s.retryInvalidEnrichment(ctx, version, time.Now())
}

func startEnrichment(ctx context.Context, s enrichmentStore, model enrichmentModel, calls int, clock func() time.Time) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	wake := s.enrichmentWakeup()
	go func() {
		defer close(done)
		if err := s.seedEnrichment(ctx); err != nil {
			if ctx.Err() == nil {
				log.Print("memory enrichment: failed to seed durable work")
			}
			return
		}
		worker := enrichmentWorker{s: s, model: model, limit: calls, now: clock}
		var backoff time.Duration
		for ctx.Err() == nil {
			next, err := worker.step(ctx)
			if errors.Is(err, errEnrichmentSuperseded) {
				continue
			}
			if err != nil && ctx.Err() == nil {
				// Retry actual storage errors with bounded backoff, not an idle poll.
				backoff = min(time.Minute, max(time.Second, 2*backoff))
				next = clock().Add(backoff)
				log.Print("memory enrichment: durable work could not advance")
			} else {
				backoff = 0
			}
			if ctx.Err() != nil {
				return
			}
			if err == nil && !next.IsZero() && !next.After(clock()) {
				continue
			}
			var timer *time.Timer
			var alarm <-chan time.Time
			if !next.IsZero() {
				timer = time.NewTimer(next.Sub(clock()))
				alarm = timer.C
			}
			select {
			case <-ctx.Done():
			case <-wake:
			case <-alarm:
			}
			if timer != nil {
				timer.Stop()
			}
		}
	}()
	return func() { cancel(); <-done }
}

type enrichmentWorker struct {
	s          enrichmentStore
	model      enrichmentModel
	limit      int
	now        func() time.Time
	attempts   []time.Time
	checkpoint func(context.Context) error
}

func (w *enrichmentWorker) step(ctx context.Context) (time.Time, error) {
	now := w.now()
	if w.checkpoint != nil {
		err := w.checkpoint(ctx)
		if err == nil || errors.Is(err, errEnrichmentSuperseded) {
			w.checkpoint = nil
		}
		return now, err
	}
	job, next, err := w.s.nextEnrichment(ctx, now)
	if err != nil || job.Key == "" {
		return next, err
	}
	j, err := decodeEnrichmentJob(job)
	if err != nil {
		return time.Time{}, err
	}
	input, err := w.s.enrichmentInput(ctx, j.Version, now)
	if errors.Is(err, ErrGraphNotFound) {
		return now, w.s.updateEnrichment(ctx, job, nil, nil)
	}
	if err != nil {
		return time.Time{}, err
	}
	if input.source.LineageID != job.Key {
		return now, w.s.updateEnrichment(ctx, job, nil, nil)
	}

	finish := func(replacement GraphWork, j enrichmentJob) (time.Time, error) {
		replacement = withEnrichmentJob(replacement, j)
		return now, w.saveCheckpoint(ctx, job, replacement)
	}
	stage := "extract"
	var offered [][]enrichmentCandidate
	var payload any = input.extractPayload()
	count := &j.ExtractionAttempts
	if j.Extract != nil {
		if len(j.Extract.Mentions) == 0 || j.Resolve != nil {
			return now, w.commitCompletion(ctx, job, j, input)
		}
		stage = "resolve"
		offered = input.candidates(j.Extract.Mentions)
		count = &j.ResolutionAttempts
		payload = input.resolvePayload(j.Extract.Mentions, offered)
	}
	if *count >= 2 {
		j.Status = enrichFailed
		return finish(job, j)
	}
	// The rolling window counts every dispatch, including timeout/cancellation.
	w.attempts = slices.DeleteFunc(w.attempts, func(at time.Time) bool { return !at.Add(time.Hour).After(now) })
	if len(w.attempts) >= w.limit {
		return w.attempts[0].Add(time.Hour), nil
	}

	// Reserve the attempt before calling out, so a restart cannot exceed the
	// per-version budget. Never hold the authority lock across inference.
	reserved := job
	(*count)++
	reserved.DueAt = graphTime(now.Add(time.Minute))
	reserved = withEnrichmentJob(reserved, j)
	dispatch := enrichmentCommit{now: w.now(), input: input, checkDispatch: func(fresh enrichmentInput) bool {
		var current any = fresh.extractPayload()
		if stage == "resolve" {
			offers := fresh.candidates(j.Extract.Mentions)
			current = fresh.resolvePayload(j.Extract.Mentions, offers)
		}
		return equalEnrichmentPayload(payload, current)
	}}
	if err := w.s.updateEnrichment(ctx, job, &reserved, &dispatch); err != nil {
		return now, err
	}
	w.attempts = append(w.attempts, w.now())
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	raw, err := w.model.completeEnrichment(callCtx, stage, payload)
	if err == nil {
		err = callCtx.Err()
	}
	cancel()
	job = reserved
	if ctx.Err() != nil {
		// The reservation is durable. On restart the unfinished stage can use
		// its remaining attempt; there is no partial graph commit to roll back.
		return time.Time{}, ctx.Err()
	}
	if err != nil {
		next := reserved
		var invalid enrichmentInvalid
		switch {
		case errors.As(err, &invalid):
			j.Status = enrichInvalid
			next.LastError = string(invalid)
		case *count >= 2 || !transientEnrichmentError(err):
			j.Status = enrichFailed
			next.LastError = "provider_failed"
		default:
			next.DueAt = graphTime(w.now().Add(time.Minute))
			next.LastError = "provider_transient"
		}
		return finish(next, j)
	}

	var resultErr error
	nextJob := reserved
	nextJob.LastError = ""
	nextJob.DueAt = graphTime(w.now())
	if stage == "extract" {
		result, err := input.validateExtraction(raw)
		resultErr = err
		if err == nil {
			j.Extract = &result
			return finish(nextJob, j)
		}
	} else {
		choices, err := input.validateResolution(raw, j.Extract.Mentions, offered)
		resultErr = err
		if err == nil {
			// Checkpoint the valid result before any authority mutation. A transient
			// graph transaction error must not cause another provider completion.
			j.Resolve = &enrichmentResolution{Choices: choices}
			checkpoint := withEnrichmentJob(nextJob, j)
			if err := w.saveCheckpoint(ctx, job, checkpoint); err != nil {
				return now, err
			}
			return now, w.commitCompletion(ctx, checkpoint, j, input)
		}
	}
	j.Status = enrichInvalid
	nextJob.LastError = "invalid_output"
	var invalid enrichmentInvalid
	if errors.As(resultErr, &invalid) {
		nextJob.LastError = string(invalid)
	}
	return finish(nextJob, j)
}

func equalEnrichmentPayload(a, b any) bool {
	av, _ := json.Marshal(a)
	bv, _ := json.Marshal(b)
	return string(av) == string(bv)
}

func (w *enrichmentWorker) saveCheckpoint(ctx context.Context, job, next GraphWork) error {
	w.checkpoint = func(ctx context.Context) error { return w.s.updateEnrichment(ctx, job, &next, nil) }
	err := w.checkpoint(ctx)
	if err == nil || errors.Is(err, errEnrichmentSuperseded) {
		w.checkpoint = nil
	}
	return err
}

func (w *enrichmentWorker) commitCompletion(ctx context.Context, job GraphWork, j enrichmentJob, input enrichmentInput) error {
	var targetIDs []string
	for _, l := range j.Extract.Links {
		targetIDs = append(targetIDs, l.Target)
	}
	now := w.now()
	if len(targetIDs) > 0 {
		var err error
		input, err = w.s.enrichmentInput(ctx, j.Version, now, targetIDs...)
		if err != nil {
			return err
		}
	}
	var choices []enrichmentChoice
	if j.Resolve != nil {
		choices = j.Resolve.Choices
	}
	for _, c := range choices {
		if c.Choice == "abstain" || c.Choice == "new" {
			continue
		}
		if c.Mention < 0 || c.Mention >= len(j.Extract.Mentions) || !slices.ContainsFunc(input.aliases, func(a enrichmentAlias) bool {
			return a.MentionID == c.OfferedMention && a.EntityID == c.Choice && a.Kind == j.Extract.Mentions[c.Mention].Kind && enrichmentEvidence(c.Evidence, input.source.ID, a.RecordID)
		}) {
			return w.invalidateCompletion(ctx, job, j)
		}
	}
	changes, err := input.changes(*j.Extract, choices, now)
	if err != nil {
		return w.invalidateCompletion(ctx, job, j)
	}
	done := j
	done.Status, done.Extract, done.Resolve = enrichDone, nil, nil
	next := withEnrichmentJob(job, done)
	err = w.s.updateEnrichment(ctx, job, &next, &enrichmentCommit{now: now, input: input, changes: changes, targets: targetIDs})
	if errors.Is(err, ErrGraphNotFound) || errors.Is(err, ErrGraphConflict) {
		return w.invalidateCompletion(ctx, job, j)
	}
	return err
}

func (w *enrichmentWorker) invalidateCompletion(ctx context.Context, job GraphWork, j enrichmentJob) error {
	j.Status = enrichInvalid
	next := withEnrichmentJob(job, j)
	next.LastError = "stale_evidence"
	return w.s.updateEnrichment(ctx, job, &next, nil)
}

type enrichmentInvalid string

func (e enrichmentInvalid) Error() string { return fmt.Sprintf("invalid enrichment: %s", string(e)) }

func addEnrichmentInvalid(status *GraphStatus, reason string, count int) {
	// Use only closed reasons; no provider text or version identity is ever
	// exposed by the operator.read diagnostics method.
	switch reason {
	case "invalid_shape", "input_limit", "output_limit", "invalid_span", "duplicate_mention", "invalid_predicate", "unknown_or_hidden_evidence", "duplicate_link", "missing_resolution", "invalid_resolution", "stale_span", "stale_evidence", "invalid_evidence", "invalid_provider_response":
	default:
		reason = "invalid_output"
	}
	if status.EnrichmentInvalid == nil {
		status.EnrichmentInvalid = map[string]int{}
	}
	status.EnrichmentInvalid[reason] += count
	status.EnrichmentHealth = "invalid_work"
}
