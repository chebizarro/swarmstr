package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"metiq/internal/store/state"
)

// TranscriptCorpus is the bounded, structured input supplied to a model
// extractor. Keeping entries structured preserves provenance and avoids prompt
// parsing conventions in the memory package.
type TranscriptCorpus struct {
	SessionID string                     `json:"session_id"`
	Entries   []state.TranscriptEntryDoc `json:"entries"`
}

// ModelMemoryCandidate is the structured contract returned by a model-assisted
// extractor. Key is an optional stable semantic slot (for example
// "user/editor-preference") used to resolve conflicting candidates.
type ModelMemoryCandidate struct {
	Key        string   `json:"key,omitempty"`
	Text       string   `json:"text"`
	Type       string   `json:"type,omitempty"`
	Topic      string   `json:"topic,omitempty"`
	Keywords   []string `json:"keywords,omitempty"`
	Confidence float64  `json:"confidence,omitempty"`
	SourceRefs []string `json:"source_refs,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// ModelMemoryExtractor is implemented by inference adapters outside this
// package. Implementations should return structured candidates, not free text.
type ModelMemoryExtractor interface {
	ExtractMemories(ctx context.Context, corpus TranscriptCorpus) ([]ModelMemoryCandidate, error)
}

// ModelExtractionConfig controls validation and safe fallback behavior.
type ModelExtractionConfig struct {
	MinConfidence    float64 `json:"min_confidence,omitempty"`
	MaxCandidates    int     `json:"max_candidates,omitempty"`
	MaxTextBytes     int     `json:"max_text_bytes,omitempty"`
	MaxCorpusEntries int     `json:"max_corpus_entries,omitempty"`
	MaxCorpusBytes   int     `json:"max_corpus_bytes,omitempty"`
	FallbackOnEmpty  bool    `json:"fallback_on_empty,omitempty"`
}

func DefaultModelExtractionConfig() ModelExtractionConfig {
	return ModelExtractionConfig{MinConfidence: 0.55, MaxCandidates: 24, MaxTextBytes: 2048, MaxCorpusEntries: 200, MaxCorpusBytes: 100_000, FallbackOnEmpty: true}
}

// ModelExtractionResult reports model/fallback behavior and ready-to-store docs.
type ModelExtractionResult struct {
	Documents          []state.MemoryDoc `json:"documents,omitempty"`
	ModelCandidates    int               `json:"model_candidates,omitempty"`
	RejectedCandidates int               `json:"rejected_candidates,omitempty"`
	DuplicatesSkipped  int               `json:"duplicates_skipped,omitempty"`
	UsedFallback       bool              `json:"used_fallback,omitempty"`
	ModelError         string            `json:"model_error,omitempty"`
}

// ModelExtractionPipeline validates and promotes model candidates while
// retaining ExtractFromTurn as a safe compatibility fallback.
type ModelExtractionPipeline struct {
	extractor ModelMemoryExtractor
	store     Store
	cfg       ModelExtractionConfig
}

func NewModelExtractionPipeline(extractor ModelMemoryExtractor, store Store, cfg ModelExtractionConfig) *ModelExtractionPipeline {
	zeroConfig := cfg == (ModelExtractionConfig{})
	defaults := DefaultModelExtractionConfig()
	if cfg.MinConfidence <= 0 || cfg.MinConfidence > 1 {
		cfg.MinConfidence = defaults.MinConfidence
	}
	if cfg.MaxCandidates <= 0 {
		cfg.MaxCandidates = defaults.MaxCandidates
	}
	if cfg.MaxTextBytes <= 0 {
		cfg.MaxTextBytes = defaults.MaxTextBytes
	}
	if cfg.MaxCorpusEntries <= 0 {
		cfg.MaxCorpusEntries = defaults.MaxCorpusEntries
	}
	if cfg.MaxCorpusBytes <= 0 {
		cfg.MaxCorpusBytes = defaults.MaxCorpusBytes
	}
	// A zero-value config should be safe by default.
	if zeroConfig {
		cfg.FallbackOnEmpty = true
	}
	return &ModelExtractionPipeline{extractor: extractor, store: store, cfg: cfg}
}

// ExtractTranscript runs one explicit extraction pass. Model errors are
// reported but do not fail the turn; deterministic heuristics are used instead.
func (p *ModelExtractionPipeline) ExtractTranscript(ctx context.Context, corpus TranscriptCorpus) ModelExtractionResult {
	result := ModelExtractionResult{}
	if p == nil {
		return result
	}
	corpus = boundTranscriptCorpus(corpus, p.cfg)
	var candidates []ModelMemoryCandidate
	if p.extractor != nil {
		modelCandidates, err := p.extractor.ExtractMemories(ctx, corpus)
		result.ModelCandidates = len(modelCandidates)
		if err != nil {
			result.ModelError = err.Error()
		} else {
			candidates = modelCandidates
		}
	}
	result.Documents, result.RejectedCandidates = p.validateCandidates(corpus, candidates)
	hadValidModelCandidate := len(result.Documents) > 0
	result.Documents, result.DuplicatesSkipped = p.deduplicate(ctx, result.Documents)
	if result.ModelError != "" || (!hadValidModelCandidate && p.cfg.FallbackOnEmpty) {
		fallback := p.heuristicFallback(corpus)
		fallback, skipped := p.deduplicate(ctx, append(result.Documents, fallback...))
		result.Documents = fallback
		result.DuplicatesSkipped += skipped
		result.UsedFallback = true
	}
	if len(result.Documents) > p.cfg.MaxCandidates {
		result.Documents = result.Documents[:p.cfg.MaxCandidates]
	}
	return result
}

// ExtractAndStoreTranscript atomically describes the extraction pass from the
// caller's perspective; individual backend writes retain their existing
// best-effort semantics.
func (p *ModelExtractionPipeline) ExtractAndStoreTranscript(ctx context.Context, corpus TranscriptCorpus) ModelExtractionResult {
	result := p.ExtractTranscript(ctx, corpus)
	if p == nil || p.store == nil {
		return result
	}
	for _, doc := range result.Documents {
		AddDoc(ctx, p.store, doc)
	}
	return result
}

func boundTranscriptCorpus(corpus TranscriptCorpus, cfg ModelExtractionConfig) TranscriptCorpus {
	entries := corpus.Entries
	if len(entries) > cfg.MaxCorpusEntries {
		entries = entries[len(entries)-cfg.MaxCorpusEntries:]
	}
	used := 0
	start := len(entries)
	for start > 0 {
		next := len(entries[start-1].Text)
		if used > 0 && used+next > cfg.MaxCorpusBytes {
			break
		}
		used += next
		start--
		if used >= cfg.MaxCorpusBytes {
			break
		}
	}
	entries = append([]state.TranscriptEntryDoc(nil), entries[start:]...)
	if len(entries) == 1 && len(entries[0].Text) > cfg.MaxCorpusBytes {
		entries[0].Text = truncateMemoryUTF8(entries[0].Text, cfg.MaxCorpusBytes)
	}
	corpus.Entries = entries
	return corpus
}

func (p *ModelExtractionPipeline) validateCandidates(corpus TranscriptCorpus, candidates []ModelMemoryCandidate) ([]state.MemoryDoc, int) {
	if len(candidates) > p.cfg.MaxCandidates*4 {
		candidates = candidates[:p.cfg.MaxCandidates*4]
	}
	validRefs := map[string]struct{}{}
	var latestUnix int64
	for _, entry := range corpus.Entries {
		if entry.EntryID != "" {
			validRefs[entry.EntryID] = struct{}{}
		}
		if entry.Unix > latestUnix {
			latestUnix = entry.Unix
		}
	}
	if latestUnix <= 0 {
		latestUnix = time.Now().Unix()
	}
	byKey := map[string]state.MemoryDoc{}
	rejected := 0
	for _, candidate := range candidates {
		text := strings.TrimSpace(candidate.Text)
		if len(text) < 8 || candidate.Confidence < p.cfg.MinConfidence || candidate.Confidence > 1 {
			rejected++
			continue
		}
		text = truncateMemoryUTF8(text, p.cfg.MaxTextBytes)
		refs := make([]string, 0, len(candidate.SourceRefs))
		for _, ref := range candidate.SourceRefs {
			if _, ok := validRefs[ref]; ok {
				refs = append(refs, ref)
			}
		}
		if len(validRefs) > 0 && len(refs) == 0 {
			rejected++
			continue
		}
		mtype := NormalizeMemoryRecordType(candidate.Type)
		topic := strings.TrimSpace(candidate.Topic)
		if topic == "" {
			keywords := extractKeywords(text)
			if len(keywords) > 0 {
				topic = keywords[0]
			} else {
				topic = "general"
			}
		}
		key := normalizeCandidateKey(candidate.Key)
		if key == "" {
			key = mtype + "\x00" + strings.ToLower(topic) + "\x00" + normalizeMemoryText(text)
		}
		doc := state.MemoryDoc{
			Version: 1, MemoryID: stableExtractedMemoryID(corpus.SessionID, key, text), Type: mtype,
			SessionID: corpus.SessionID, SourceRef: strings.Join(refs, ","), Text: text,
			Keywords: normalizeCandidateKeywords(candidate.Keywords, text), Topic: topic, Unix: latestUnix,
			Confidence: candidate.Confidence, Source: "model_extraction",
			Meta: map[string]any{"extraction": "model", "candidate_key": key, "reason": strings.TrimSpace(candidate.Reason), "source_refs": refs},
		}
		current, exists := byKey[key]
		if !exists || preferExtractedDoc(doc, current) {
			byKey[key] = doc
		}
	}
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	docs := make([]state.MemoryDoc, 0, len(keys))
	for _, key := range keys {
		docs = append(docs, byKey[key])
	}
	return docs, rejected
}

func (p *ModelExtractionPipeline) deduplicate(ctx context.Context, docs []state.MemoryDoc) ([]state.MemoryDoc, int) {
	seen := map[string]state.MemoryDoc{}
	skipped := 0
	for _, doc := range docs {
		key := normalizeMemoryText(doc.Text)
		if current, ok := seen[key]; ok {
			skipped++
			if preferExtractedDoc(doc, current) {
				seen[key] = doc
			}
			continue
		}
		if p.store != nil {
			duplicate := false
			for _, existing := range SearchDocs(ctx, p.store, doc.Text, 8) {
				if normalizeMemoryText(existing.Text) == key {
					duplicate = true
					break
				}
			}
			if duplicate {
				skipped++
				continue
			}
		}
		seen[key] = doc
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]state.MemoryDoc, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out, skipped
}

func (p *ModelExtractionPipeline) heuristicFallback(corpus TranscriptCorpus) []state.MemoryDoc {
	var out []state.MemoryDoc
	for _, entry := range corpus.Entries {
		if entry.Deleted {
			continue
		}
		out = append(out, ExtractFromTurn(corpus.SessionID, entry.Role, entry.EntryID, entry.Text, entry.Unix)...)
	}
	return out
}

func preferExtractedDoc(candidate, current state.MemoryDoc) bool {
	if candidate.Confidence != current.Confidence {
		return candidate.Confidence > current.Confidence
	}
	return candidate.Text < current.Text
}

func normalizeCandidateKey(key string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(key))), "-")
}

func normalizeMemoryText(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(text))), " ")
}

func normalizeCandidateKeywords(keywords []string, text string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, 8)
	for _, keyword := range append(append([]string(nil), keywords...), extractKeywords(text)...) {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if len(keyword) < 2 {
			continue
		}
		if _, ok := seen[keyword]; ok {
			continue
		}
		seen[keyword] = struct{}{}
		out = append(out, keyword)
		if len(out) == 8 {
			break
		}
	}
	return out
}

func stableExtractedMemoryID(sessionID, key, text string) string {
	h := sha256.Sum256([]byte(sessionID + "\x00" + key + "\x00" + normalizeMemoryText(text)))
	return "model:" + hex.EncodeToString(h[:12])
}

func truncateMemoryUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && (text[cut]&0xc0) == 0x80 {
		cut--
	}
	return strings.TrimSpace(text[:cut])
}

// ModelMemoryConsolidator can drive both promotion summaries and explicit
// dreaming narratives through the existing promotion infrastructure.
type ModelMemoryConsolidator interface {
	ConsolidateMemories(ctx context.Context, phase DreamingPhase, memories []IndexedMemory) (string, error)
}

// ConfigureModelAssistedPromotion installs a model summarizer on the existing
// promotion manager. Promotion thresholds and persistence remain unchanged.
//
// Concurrency contract (swarmstr-r34j): the summarizer runs inside promoteGroup
// while BOTH the store maintenance gate (maintenanceMu) and PromotionManager.mu
// are held. It MUST NOT re-enter any store maintenance operation on the same
// backend (Promote, RunDreamingPhases, CompactMemoryRecords, RepairMemoryHealth,
// MemoryMigrationApply, RunREMHarness) or it will self-deadlock on the
// non-reentrant gate. A pure text/LLM summarizer (the intended use) is safe.
func ConfigureModelAssistedPromotion(manager *PromotionManager, consolidator ModelMemoryConsolidator) {
	if manager == nil || consolidator == nil {
		return
	}
	manager.SetSummarizer(func(memories []IndexedMemory) (string, error) {
		return consolidator.ConsolidateMemories(context.Background(), DreamingPhaseLight, memories)
	})
}

// RunModelAssistedDreaming explicitly invokes the existing phased scheduler
// with a model narrative builder. No timers or polling are introduced.
func RunModelAssistedDreaming(ctx context.Context, manager *PromotionManager, cfg DreamingConfig, consolidator ModelMemoryConsolidator) (*DreamingResult, error) {
	if consolidator == nil {
		return RunDreamingPhases(manager, cfg, nil)
	}
	builder := func(phase DreamingPhase, candidates []PromotionCandidate, promoted int) (string, error) {
		memories := make([]IndexedMemory, 0, len(candidates))
		for _, candidate := range candidates {
			memories = append(memories, candidate.Memory)
		}
		text, err := consolidator.ConsolidateMemories(ctx, phase, memories)
		if err != nil {
			return "", fmt.Errorf("model-assisted dreaming %s: %w", phase, err)
		}
		return text, nil
	}
	return RunDreamingPhases(manager, cfg, builder)
}

// Graph enrichment uses a separate, closed response format. No prose or
// provider-supplied provenance is retained in the durable checkpoint.
type enrichmentMention struct {
	Start      int        `json:"start"`
	End        int        `json:"end"`
	Kind       EntityKind `json:"kind"`
	Confidence float64    `json:"confidence"`
}
type enrichmentLink struct {
	Target     string   `json:"target"`
	Kind       LinkKind `json:"kind"`
	Confidence float64  `json:"confidence"`
	Evidence   []string `json:"evidence"`
}
type enrichmentExtraction struct {
	Mentions []enrichmentMention `json:"mentions"`
	Links    []enrichmentLink    `json:"links"`
}
type enrichmentChoice struct {
	OfferedMention string   `json:"offered_mention,omitempty"`
	Mention        int      `json:"mention"`
	Choice         string   `json:"choice"`
	Confidence     float64  `json:"confidence"`
	Evidence       []string `json:"evidence"`
}
type enrichmentResolution struct {
	Choices []enrichmentChoice `json:"choices"`
}

type enrichmentExcerpt struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}
type enrichmentCandidate struct {
	Entity     string `json:"entity"`
	Evidence   string `json:"evidence"`
	Label      string `json:"label"`
	Snippet    string `json:"snippet"`
	mentionID  string
	exact      bool
	similarity int
	vector     float64
}
type enrichmentMentionInput struct {
	Index      int                   `json:"mention"`
	Start      int                   `json:"start"`
	End        int                   `json:"end"`
	Kind       EntityKind            `json:"kind"`
	Candidates []enrichmentCandidate `json:"candidates"`
}
type enrichmentExtractInput struct {
	Source  enrichmentExcerpt   `json:"source"`
	Targets []enrichmentExcerpt `json:"targets"`
}
type enrichmentResolveInput struct {
	Source   enrichmentExcerpt        `json:"source"`
	Mentions []enrichmentMentionInput `json:"mentions"`
}

func clipEnrichmentText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

func (i enrichmentInput) extractPayload() enrichmentExtractInput {
	p := enrichmentExtractInput{Source: enrichmentExcerpt{i.source.ID, clipEnrichmentText(i.source.Text, enrichmentTextBytes)}, Targets: []enrichmentExcerpt{}}
	for enrichmentPayloadSize(p) > 4800 && len(p.Source.Text) > 0 {
		p.Source.Text = clipEnrichmentText(p.Source.Text, len(p.Source.Text)/2)
	}
	for _, r := range i.records {
		p.Targets = append(p.Targets, enrichmentExcerpt{r.ID, clipEnrichmentText(r.Text, 160)})
	}
	// JSON escaping can expand a record substantially. Keep only what actually
	// fits, and validate results against this exact offered data.
	for len(p.Targets) > 0 && enrichmentPayloadSize(p) > 6000 {
		p.Targets = p.Targets[:len(p.Targets)-1]
	}
	return p
}
func enrichmentPayloadSize(p any) int { b, _ := json.Marshal(p); return len(b) }

func (i enrichmentInput) resolvePayload(mentions []enrichmentMention, offers [][]enrichmentCandidate) enrichmentResolveInput {
	p := enrichmentResolveInput{Source: i.extractPayload().Source, Mentions: make([]enrichmentMentionInput, len(mentions))}
	for idx, m := range mentions {
		p.Mentions[idx] = enrichmentMentionInput{idx, m.Start, m.End, m.Kind, offers[idx]}
	}
	for enrichmentPayloadSize(p) > 6000 {
		trimmed := false
		for idx := len(offers) - 1; idx >= 0; idx-- {
			if n := len(offers[idx]); n > 0 {
				// The worker validates against the same offers. Dropped exact matches
				// are still counted independently when allowing new entities.
				offers[idx] = offers[idx][:n-1]
				p.Mentions[idx].Candidates = offers[idx]
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}
	return p
}

func (i enrichmentInput) candidates(mentions []enrichmentMention) [][]enrichmentCandidate {
	out := make([][]enrichmentCandidate, len(mentions))
	for idx, m := range mentions {
		label := graphNormalizeLabel(i.source.Text[m.Start:m.End])
		best := map[string]enrichmentCandidate{}
		for _, a := range i.aliases {
			if a.Kind != m.Kind || a.RecordID == i.source.ID {
				continue
			}
			normalized := graphNormalizeLabel(a.Label)
			score := enrichmentLexicalSimilarity(label, normalized)
			vector := i.vectors[a.RecordID]
			if score == 0 && vector <= 0 {
				continue
			}
			c := enrichmentCandidate{Entity: a.EntityID, Evidence: a.RecordID, Label: clipEnrichmentText(a.Label, 100), Snippet: clipEnrichmentText(a.Snippet, 160), mentionID: a.MentionID, exact: normalized == label, similarity: score, vector: vector}
			old, ok := best[c.Entity]
			if !ok || (c.exact && !old.exact) || (c.exact == old.exact && (compareEnrichmentCandidate(c, old) < 0)) {
				best[c.Entity] = c
			}
		}
		out[idx] = []enrichmentCandidate{}
		for _, c := range best {
			out[idx] = append(out[idx], c)
		}
		slices.SortFunc(out[idx], compareEnrichmentCandidate)
		if len(out[idx]) > 8 {
			out[idx] = out[idx][:8]
		}
	}
	return out
}

func compareEnrichmentCandidate(a, b enrichmentCandidate) int {
	if a.exact != b.exact {
		if a.exact {
			return -1
		}
		return 1
	}
	if a.similarity != b.similarity {
		return b.similarity - a.similarity
	}
	if a.similarity == 0 && a.vector != b.vector {
		if a.vector > b.vector {
			return -1
		}
		return 1
	}
	if order := strings.Compare(a.Entity, b.Entity); order != 0 {
		return order
	}
	if order := strings.Compare(a.Evidence, b.Evidence); order != 0 {
		return order
	}
	return strings.Compare(a.mentionID, b.mentionID)
}

func enrichmentLexicalSimilarity(a, b string) int {
	if a == b {
		return 1000
	}
	var overlap int
	aw, bw := strings.Fields(a), strings.Fields(b)
	for _, w := range aw {
		if len(w) >= 3 && slices.Contains(bw, w) {
			overlap++
		}
	}
	return 200 * overlap / (1 + len(aw) + len(bw))
}

func enrichmentObject(props map[string]any) map[string]any {
	required := make([]string, 0, len(props))
	for k := range props {
		required = append(required, k)
	}
	slices.Sort(required)
	return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": required}
}
func enrichmentArray(item map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": item}
}
func enrichmentSchema(stage string) map[string]any {
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	num := map[string]any{"type": "number"}
	if stage == "resolve" {
		return enrichmentObject(map[string]any{"choices": enrichmentArray(enrichmentObject(map[string]any{"mention": integer, "choice": str, "confidence": num, "evidence": enrichmentArray(str)}))})
	}
	return enrichmentObject(map[string]any{
		"mentions": enrichmentArray(enrichmentObject(map[string]any{"start": integer, "end": integer, "kind": str, "confidence": num})),
		"links":    enrichmentArray(enrichmentObject(map[string]any{"target": str, "kind": str, "confidence": num, "evidence": enrichmentArray(str)})),
	})
}

// Strictly validate presence, type, duplicates and unknown fields even for a
// provider whose native schema format is advisory.
func decodeEnrichment(raw, stage string, out any) error {
	bad := enrichmentInvalid("invalid_shape")
	if len(raw) > 8192 || !utf8.ValidString(raw) {
		return bad
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	if !validateEnrichmentJSON(d, enrichmentSchema(stage)) {
		return bad
	}
	if _, err := d.Token(); err != io.EOF {
		return bad
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return bad
	}
	return nil
}

func validateEnrichmentJSON(d *json.Decoder, schema map[string]any) bool {
	v, err := d.Token()
	if err != nil {
		return false
	}
	switch schema["type"] {
	case "object":
		if v != json.Delim('{') {
			return false
		}
		props := schema["properties"].(map[string]any)
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			key, ok := k.(string)
			rule, exists := props[key].(map[string]any)
			if err != nil || !ok || !exists || seen[key] || !validateEnrichmentJSON(d, rule) {
				return false
			}
			seen[key] = true
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}') && len(seen) == len(props)
	case "array":
		if v != json.Delim('[') {
			return false
		}
		for d.More() {
			if !validateEnrichmentJSON(d, schema["items"].(map[string]any)) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	case "string":
		_, ok := v.(string)
		return ok
	case "number", "integer":
		_, ok := v.(json.Number)
		return ok
	}
	return false
}

func (i enrichmentInput) validateExtraction(raw string) (enrichmentExtraction, error) {
	var out enrichmentExtraction
	if err := decodeEnrichment(raw, "extract", &out); err != nil {
		return out, err
	}
	if len(out.Mentions) > 12 || len(out.Links) > 8 {
		return out, enrichmentInvalid("output_limit")
	}
	p := i.extractPayload()
	seen := map[[3]string]bool{}
	for _, m := range out.Mentions {
		text := p.Source.Text
		if m.Start < 0 || m.End <= m.Start || m.End > len(text) || !utf8.RuneStart(text[m.Start]) ||
			(m.End < len(text) && !utf8.RuneStart(text[m.End])) || !m.Kind.Valid() || !enrichmentConfidence(m.Confidence) ||
			graphNormalizeLabel(text[m.Start:m.End]) == "" {
			return out, enrichmentInvalid("invalid_span")
		}
		key := [3]string{strconv.Itoa(m.Start), strconv.Itoa(m.End), string(m.Kind)}
		if seen[key] {
			return out, enrichmentInvalid("duplicate_mention")
		}
		seen[key] = true
	}
	for _, l := range out.Links {
		switch l.Kind {
		case LinkRelatedTo, LinkSupports, LinkRefines, LinkPartOf, LinkCausedBy, LinkContradicts:
		default:
			return out, enrichmentInvalid("invalid_predicate")
		}
		if !enrichmentConfidence(l.Confidence) || !slices.ContainsFunc(p.Targets, func(r enrichmentExcerpt) bool { return r.ID == l.Target }) ||
			!enrichmentEvidence(l.Evidence, i.source.ID, l.Target) {
			return out, enrichmentInvalid("unknown_or_hidden_evidence")
		}
		key := [3]string{l.Target, string(l.Kind), ""}
		if seen[key] {
			return out, enrichmentInvalid("duplicate_link")
		}
		seen[key] = true
	}
	return out, nil
}

func enrichmentConfidence(f float64) bool { return f >= 0 && f <= 1 }
func enrichmentEvidence(ids []string, a, b string) bool {
	return a != b && len(ids) == 2 && slices.Contains(ids, a) && slices.Contains(ids, b)
}

func (i enrichmentInput) validateResolution(raw string, mentions []enrichmentMention, offers [][]enrichmentCandidate) ([]enrichmentChoice, error) {
	var out enrichmentResolution
	if err := decodeEnrichment(raw, "resolve", &out); err != nil {
		return nil, err
	}
	if len(out.Choices) != len(mentions) {
		return nil, enrichmentInvalid("missing_resolution")
	}
	seen := map[int]bool{}
	for idx, c := range out.Choices {
		if c.Mention < 0 || c.Mention >= len(mentions) || seen[c.Mention] || !enrichmentConfidence(c.Confidence) {
			return nil, enrichmentInvalid("invalid_resolution")
		}
		seen[c.Mention] = true
		switch c.Choice {
		case "abstain":
			if len(c.Evidence) != 0 {
				return nil, enrichmentInvalid("unknown_or_hidden_evidence")
			}
		case "new":
			if len(c.Evidence) != 1 || c.Evidence[0] != i.source.ID {
				return nil, enrichmentInvalid("unknown_or_hidden_evidence")
			}
		default:
			n := slices.IndexFunc(offers[c.Mention], func(a enrichmentCandidate) bool {
				return a.Entity == c.Choice && enrichmentEvidence(c.Evidence, i.source.ID, a.Evidence)
			})
			if n < 0 {
				return nil, enrichmentInvalid("unknown_or_hidden_evidence")
			}
			out.Choices[idx].OfferedMention = offers[c.Mention][n].mentionID
		}
	}
	slices.SortFunc(out.Choices, func(a, b enrichmentChoice) int { return a.Mention - b.Mention })
	return out.Choices, nil
}

func (i enrichmentInput) changes(ex enrichmentExtraction, choices []enrichmentChoice, now time.Time) ([]GraphChange, error) {
	var out []GraphChange
	prov := GraphProvenance{SourceClass: GraphSourceModel, ActorID: enrichmentActor, Evidence: []GraphEvidence{{i.source.ID, EvidenceSource}}}
	newlyNamed := map[[2]string]bool{}
	for j, m := range ex.Mentions {
		if m.Start < 0 || m.End > len(i.source.Text) || m.Start >= m.End || j >= len(choices) {
			return nil, enrichmentInvalid("stale_span")
		}
		c := choices[j]
		label := i.source.Text[m.Start:m.End]
		key := graphNormalizeLabel(label)
		distinct := map[string]bool{}
		for _, a := range i.aliases {
			if a.Kind == m.Kind && graphNormalizeLabel(a.Label) == key {
				distinct[a.EntityID] = true
			}
		}
		var entity *MemoryEntity
		entityID := ""
		var evidence string
		if c.Confidence >= .85 {
			switch c.Choice {
			case "new":
				k := [2]string{string(m.Kind), key}
				if len(distinct) == 0 && !newlyNamed[k] {
					entityID = NewMemoryRecordID()
					newlyNamed[k] = true
					entity = &MemoryEntity{ID: entityID, Kind: m.Kind, PartitionKey: i.source.PartitionKey, CreatedAt: now, Provenance: prov}
				}
			case "abstain":
			default:
				// For people, a literal-name match is never sufficient corroboration.
				// Abstain on ambiguous exact-name support, including evidence not offered
				// because of the candidate/input cap.
				if len(distinct) <= 1 {
					for _, a := range i.aliases {
						if a.MentionID == c.OfferedMention && a.EntityID == c.Choice && a.Kind == m.Kind && enrichmentEvidence(c.Evidence, i.source.ID, a.RecordID) &&
							(m.Kind != EntityPerson || graphNormalizeLabel(a.Label) != key) {
							entityID, evidence = c.Choice, a.RecordID
							break
						}
					}
				}
			}
		}
		mentionID := StableMemoryRecordID("graph-mention", i.source.ID, strconv.Itoa(m.Start), strconv.Itoa(m.End), string(m.Kind))
		ap := prov
		if evidence != "" {
			ap.Evidence = append(slices.Clone(prov.Evidence), GraphEvidence{evidence, EvidenceSupport})
		}
		out = append(out, PutGraphMentions{Mentions: []MemoryMention{{ID: mentionID, RecordID: i.source.ID, Kind: m.Kind, Label: label, ByteStart: m.Start, ByteEnd: m.End, Confidence: m.Confidence, Provenance: prov}},
			Entity: entity, Assignments: []MentionAssignment{{RevisionID: NewMemoryRecordID(), MentionID: mentionID, EntityID: entityID, CreatedAt: now, Provenance: ap}}})
	}
	for _, l := range ex.Links {
		idx := slices.IndexFunc(i.records, func(r MemoryRecord) bool { return r.ID == l.Target })
		if idx < 0 {
			return nil, ErrGraphNotFound
		}
		target := i.records[idx]
		linkID := StableMemoryRecordID("graph-enrichment-link", i.source.ID, l.Target, string(l.Kind))
		revision := NewMemoryRecordID()
		p := prov
		p.Evidence = append(slices.Clone(prov.Evidence), GraphEvidence{l.Target, EvidenceTarget})
		p.AssertionKey = linkID
		out = append(out, PutGraphLink{Link: MemoryLink{LinkID: linkID, PartitionKey: i.source.PartitionKey, Kind: l.Kind, SrcLineageID: i.source.LineageID, DstLineageID: target.LineageID, Producer: enrichmentActor, AssertionKey: linkID, HeadRevisionID: revision},
			Revision: MemoryLinkRevision{RevisionID: revision, LinkID: linkID, State: LinkProposed, Confidence: l.Confidence, CreatedAt: now, Provenance: p}})
	}
	return out, nil
}
