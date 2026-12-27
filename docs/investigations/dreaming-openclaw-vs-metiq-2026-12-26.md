# Investigation: OpenClaw "dreaming" — what it is, and how to implement it in metiq

## Summary
OpenClaw "dreaming" was a nightly background memory-consolidation sweep (Light → REM → Deep) that promoted frequently recalled short-term material into `MEMORY.md` and wrote an LLM-narrated `DREAMS.md` diary. **OpenClaw removed it on 2026-12-17 (PR #222218)** after it produced zero promotions from 2,974 candidate appearances over 30 nights in one active workspace, replacing it with explicit, previewable, reversible session import into ordinary memory. **metiq already ports most of the surface** (qc53, commit `665b108c`): a diary store, doctor.memory.* RPCs, an opt-in 6h worker and Light/REM promotion. But it is **not live**: no production retrieval path writes `recall_tracking`, so the worker has no input. A silent second-flush bug, a silent mixed-partition drop and a cleartext outbox fallback make it worse. Recommendation: don't build more dreaming for parity. Fix the recall-evidence pipeline and correctness bugs first, make explicit preview/apply consolidation the primary workflow, and only then trial scheduled automation against measured value.

## Question
- What is OpenClaw's "dreaming" feature (purpose, phases, triggers, storage, outputs, user surface)?
- How would we implement it in metiq (swarmstr)?

## Initial observations (Phase 1)
- metiq **already has** a dreaming subsystem:
  - `internal/memory/dreaming.go` (261 lines), `internal/memory/dream_diary.go` (800), `internal/memory/dream_diary_backfill.go` (237)
  - `internal/cron/dreaming.go` (66), `cmd/metiqd/dreaming_job.go` (193)
  - Landed in commit `665b108c` (2026-07-25, "persisted dream-diary + grounded-short-term subsystem (qc53)"), parity-driven against openclaw's `doctor.memory.*` gateway methods.
- OpenClaw checkout: `/Users/bizarro/Documents/Dev/openclaw` @ `6462ce248` (2026-12-18).
  - `extensions/memory-core/src/dreaming-state.ts`, `dreaming-dreams-file.ts`, `migration/doctor-dreaming-{cron,state}.ts`
  - `src/memory-host-sdk/retired-dreaming-cron.ts`, `src/state/dreaming-startup-admission.test.ts`
  - Docs: `docs/gateway/doctor/workspace-and-dreams.md`, `docs/cli/memory.md`, `docs/concepts/agent-workspace.md`, many release notes.
- Hypotheses:
  - H1: OpenClaw dreaming = periodic background memory consolidation (light/deep/REM-style phases) that promotes short-term recall into long-term memory and writes a human-readable DREAMS.md diary.
  - H2: OpenClaw has since moved/retired the cron-based design (retired-dreaming-cron) — metiq's port may be against an older shape.
  - H3: metiq's port is partial (deterministic narrative, no LLM-written diary, default OFF, gaps in phases/scoring).

## Background / Prior Research

### What OpenClaw dreaming was (as shipped in v2026.8.1)
Source: v2026.8.1 `docs/concepts/dreaming.md`, `src/memory-host-sdk/dreaming.ts` (upstream tag; local checkout is shallow).
- **Purpose:** background memory consolidation. Turns frequently/recently recalled short-term material into durable `MEMORY.md` entries, plus a human-readable diary (`DREAMS.md`).
- **Phases** (one managed cron sweep, Light → REM → Deep):
  - **Light sleep:** gathers recent short-term recall events, daily notes and eligible session transcripts; dedupes; stages candidates + reinforcement signals. Session ingestion limited to interactive sessions, redacted, with previously-recalled context stripped (avoids self-relearning).
  - **REM sleep:** extracts recurring themes/reflections; adds reinforcement boost. Does not write `MEMORY.md`.
  - **Deep sleep:** ranks candidates, **re-reads live source snippets** (no promoting stale/deleted text), the only phase that writes durable entries to `MEMORY.md`. Optionally a tool-free LLM completion chooses add/merge/supersede; falls back to append-only promotion.
- **Scoring (Deep):** relevance 0.30, frequency 0.24, query diversity 0.15, recency 0.15, multi-day recurrence 0.10, conceptual richness 0.06, + decaying Light/REM boost. All gates must pass: `minScore 0.75`, `minRecallCount 3`, `minUniqueQueries 3`. Other defaults: `limit 10`, `recencyHalfLifeDays 14`, `maxAgeDays 30`, `maxPromotedSnippetTokens 160`, `maxPriorEntryLossFraction 0.25`.
- **Config:** `plugins.entries.memory-core.config.dreaming` — `enabled: true` (default ON in 2026.8.1), `frequency: "0 3 * * *"`, `timezone`, `model`, `phases.{light,rem,deep}.*`.
- **Outputs:** `MEMORY.md` promotions; `DREAMS.md` narrative written by a best-effort background subagent (human-only, never a promotion source); phase reports; machine state under `memory/.dreams/` (`short-term-recall.json`, `phase-signals.json`, ingestion JSON) later moved to SQLite.
- **Surfaces:** `/dreaming status|on|off|help`; CLI `openclaw memory promote [--apply]`, `promote-explain`, `rem-harness`, `rem-backfill`; Control UI Memory → Dreams; gateway `doctor.memory.{status,dreamDiary,backfillDreamDiary,resetDreamDiary,resetGroundedShortTerm,repairDreamingArtifacts,dedupeDreamDiary}`.

### Timeline (upstream commits)
| Date | Commit | Change |
|---|---|---|
| 2026-04-03 | `4c1022c73b` | Experimental opt-in dreaming: managed cron promoting weighted short-term recalls to `MEMORY.md`; `/dreaming` + Dreams UI |
| 2026-04-05 | `2ed2dbba00`, `a1c1598742` | Diary to `dreams.md`; independently scheduled light/REM/deep phases |
| 2026-04-23 | `aca92b2906` | Cron runs as isolated agent turns (not heartbeat) |
| 2026-08-01 | `926afb66e9` | Unified authoritative state; one sweep light→REM→deep (issue #121227: per-phase cron silently ignored) |
| 2026-12-14 | `1a768bed0d` | Fix nightly sweeps stopping after ~6 min |
| **2026-12-17** | **`c2aa033e5b` (PR #222218)** | **Removed bundled Dreaming entirely**: scheduler, commands, settings, UI. Kept manual session import (`openclaw memory session-backfill`, preview/apply/rollback) writing ordinary workspace Markdown. |
| 2026-12-17 | `f98f59955f` | Upgrade fix: verify cron snapshot before retiring managed rows |

### Why OpenClaw removed it (PR #222218)
> "In one active workspace, 2,974 candidate appearances over 30 nights produced no recorded promotion. ... OpenClaw still scheduled the work and exposed a separate diary and maintenance workflow."
> "Turning Dreaming off by default would leave its scheduler, plugin activation, and maintenance commands in stock installs. Manual imports now use ordinary memory files instead of relying on future promotion."

### What OpenClaw has at HEAD (`6462ce248`)
- `src/memory-host-sdk/retired-dreaming-cron.ts:17` only classifies legacy jobs for retirement; `extensions/memory-core/src/migration/doctor-dreaming-cron.ts` retires them with verified SQLite backup.
- `extensions/memory-core/src/dreaming-state.ts` retained only for session lineage/backfill + legacy cleanup.
- Surviving replacement: **explicit** session import → Markdown (`extensions/memory-core/src/cli.ts:193–210`), and `doctor.memory.status`.
- `docs/concepts/memory.md:352–364`: `MEMORY.md`, daily notes, editable `DREAMS.md`, transcripts preserved.

## Investigator Findings

Metiq source audited at `fb974354` (unchanged by the intervening docs-only commit).

| Claim | Verdict | Evidence (file:line, short snippet) | Notes |
|---|---|---|---|
| C1 — Live retrieval does not feed promotion recall tracking | CONFIRMED | `cmd/metiqd/main.go:883–886` → `internal/agent/toolbuiltin/memory_unified.go:180,305–310` → `internal/memory/hybrid_unified.go:44–57` → `internal/memory/sqlite_unified.go:360–391` (unified query and retrieval trace). `cmd/metiqd/memory_prompt.go:699–705,721–734` records session artifacts separately and uses ordinary session/global search (`internal/memory/backend.go:651–663`; `internal/memory/qdrant.go:1167–1201,1244–1250`). Gateway: `cmd/metiqd/control_rpc_ops.go:177–186` and `internal/admin/dispatch_system.go:68–79` → `cmd/metiqd/main.go:7617–7619` use `memoryIndex.Search`. | `memory_search` is a unified-query alias, not literally a call to bare SQLite `Search`, but it also bypasses promotion tracking. The only row-populating write found is the tracker upsert (`internal/memory/promotion.go:307–323`). Each diary cycle requests a **new** manager (`internal/memory/dream_diary.go:786–799`; `internal/memory/hybrid_unified.go:263–271`) and flushes only its own initially empty pending map (`internal/memory/promotion.go:146–151,199–204,378–385`; `internal/memory/dreaming.go:86–98`). Existing persisted rows are visible, but another tracker's pending batch is not. |
| C2 — Second flush on an unpromoted row fails silently | CONFIRMED | `internal/memory/sqlite.go:416–426`: `promoted_at INTEGER`, `promoted_to TEXT`, both nullable; first upsert omits them (`internal/memory/promotion.go:307–323`). The update scans them into `PromotedAt int64` and `PromotedTo string` (`:103–104,231–250`). `Flush` replaces the pending map, then `continue`s on error and returns `nil` (`:199–227`). | The scan fails before the upsert; the drained update is lost, without a log. The separate getter uses nullable scan destinations (`:327–341`). `TestRecallTracker_DuplicateQueries` passed but only requires `RecallCount >= 1` (`internal/memory/promotion_test.go:141–175`), so it does not verify the second flush. |
| C3 — Topic-only grouping silently drops mixed-partition groups | CONFIRMED | `internal/memory/dreaming.go:108–120,160–188` (Light and REM) and `internal/memory/maintenance.go:331–348` (harness apply) both use `byTopic[topic]` and `promotedIDs, _ := ...`. `internal/memory/promotion.go:632–648` returns `nil, ErrGraphForbidden` on a partition mismatch. | The rejected group contributes candidates but zero promotions and no reported error; other groups may still promote. Ordinary `Promote` groups by topic **and** partition and counts errors (`internal/memory/promotion.go:569–612`). The harness RPC forwards `Apply` (`cmd/metiqd/control_rpc_memory_maintenance.go:147–166`). |
| C4 — Opt-in ticker; deterministic diary; cron helper unused | CONFIRMED | Startup: `cmd/metiqd/main.go:2080` → `cmd/metiqd/memory_maintenance.go:15–19`. `cmd/metiqd/dreaming_job.go:15–16,62–86,107–140`: default disabled, `6 * time.Hour`, `time.NewTicker`, `time.Second` clamp despite `min 1m` comment. `internal/memory/dream_diary.go:651–655,697–698` forces `Narratives = true` and passes `nil`; `internal/memory/dreaming.go:190–201` uses the built-in narrative. | The ticker can exist while disabled, but skips dispatch. `narratives: false` does not suppress persisted diary narratives. No production reference to `internal/cron.DreamingJob` outside its implementation (`internal/cron/dreaming.go:18–66`). |
| C5 — Cleartext outbox fallback and depth enforcement bypass | CONFIRMED | `internal/memory/dream_diary.go:340–368`: `Content: string(body)` unless an encryptor replaces it. The transaction directly inserts into `memory_events_outbox` (`:283–315`), unlike generic enqueue, which calls `enforceMemoryOutboxPendingLimitLocked` (`internal/memory/nostr_outbox.go:122–135`). | Daemon installs a NIP-44 encryptor when construction succeeds (`cmd/metiqd/main.go:1654–1660`; `cmd/metiqd/dreaming_job.go:47–59`). A configured encryptor returning an error aborts append; it does not fall back. Cleartext and fake-encrypted **local enqueue** tests passed (`internal/memory/dream_diary_test.go:103–175`); no production caller of the due/published outbox methods was found. Relay delivery was not demonstrated. |
| C6 — Default thresholds strongly favor rank 1 | PARTIAL | `internal/memory/promotion.go:77–91,403–414`: `MinRecallCount: 3`, `MinUniqueQueries: 2`, `MinScore: 0.75` applied to `avg_score`. `:175–193`: `1.0 / float64(i+1)`; `:289–298`: first-batch mean, then 70% old / 30% new-batch mean. | The thresholds and position scores are exact; “only rank-1 hits qualify” is too strong. Consistently ranking second caps the score at `0.5`, but a first batch with ranks 1, 1, 2 across three distinct queries averages `0.833` and clears all three numeric gates. This is scoring behavior, not evidence of live tracking. |

**C1 call inventory (non-test Go):** No callers of `TrackRecall`, `SearchWithTracking`, or `SearchSessionWithTracking`; the latter two are the only callers of `TrackRecalls` (`internal/memory/promotion.go:995–1007`). `NewPromotionManager` is called by `HybridIndex.DreamDiaryManager` (`internal/memory/hybrid_unified.go:268`), `SQLiteBackend.RunREMHarness` (`internal/memory/maintenance.go:305`), and the otherwise uncalled `SQLiteBackend.EnablePromotion` (`internal/memory/promotion.go:990–991`). The manager constructor is the only caller of `NewRecallTracker` (`internal/memory/promotion.go:378–385`).

**Is metiq's dreaming effectively live today?** No, not as a self-feeding daemon feature. The SQLite-backed worker is opt-in and can process already-persisted recall rows, but normal daemon retrieval does not create them. On a fresh store, switching the worker on alone produces no candidates and therefore no normal phase diary entries (`internal/memory/dream_diary.go:703–718`). The passing worker test seeds three recalls in one flush before startup (`cmd/metiqd/dreaming_job_test.go:62–86`); it does not establish live retrieval-to-diary behavior.

**Verification:** Targeted existing `go test -run` tests passed in `internal/memory` and `cmd/metiqd` (recall tracker/defaults, ordinary promotion partitioning, diary outbox, model-assisted phases, daemon worker, REM harness and prompt recall sample). `internal/cron` compiled but matched no tests. No daemon or relay run was performed.

## Investigation Log

### Phase 1.5 - OpenClaw design and history
**Findings:** Two explore probes plus `gh api` on `c2aa033e5b` / PR #222218 (see Background). Dreaming is retired at OpenClaw HEAD; the only remnants are legacy-cleanup migrations and explicit session import.
**Conclusion:** "Implementing OpenClaw dreaming" now means chasing a feature its originator deleted for lack of value.

### Phase 2 - context_builder + Oracle over metiq
**Findings:** metiq's cycle = SQL shortlist from `recall_tracking` (≥3 recalls, ≥2 unique queries, avg_score ≥0.75) → Light (rank by recency, limit 25) → REM (rank by count×score×recency, limit 100) → claim markers / optional summarized graph derivative → deterministic diary row + NIP-44 outbox stage. No Deep phase, no live-snippet re-read gate, no LLM narrative.

### Phase 3 - Pair verification (C1–C6)
**Conclusion:** C1–C5 CONFIRMED, C6 PARTIAL (see Investigator Findings). Agent spot-checked C1 (grep: zero non-test callers of `SearchWithTracking`/`SearchSessionWithTracking`/`TrackRecall`) and C2 (`internal/memory/promotion.go:236–245` scans nullable `promoted_at`/`promoted_to` from `internal/memory/sqlite.go:423–424` into `int64`/`string`; `Flush` at `promotion.go:219–224` drops the error and returns nil).

## Root Cause / Answer

### What dreaming is
An offline consolidation loop modeled on sleep stages: gather recent recall evidence (Light), reinforce recurring themes (REM), then promote only well-evidenced, re-validated snippets to durable memory (Deep), with a human-readable diary as a side output. It assumes that **retrieval frequency/diversity is a good proxy for "worth remembering"**. OpenClaw's own data contradicted that in practice (zero promotions at their gates), and the scheduler, state and diary carried ongoing maintenance cost.

### Where metiq stands
| Piece | Status in metiq |
|---|---|
| Recall evidence (input) | **Missing in production**: `memory_search` → `HybridIndex` unified query (`internal/memory/hybrid_unified.go:44–57`), prompt recall (`cmd/metiqd/memory_prompt.go:699–734`) and gateway `memory.search` (`cmd/metiqd/control_rpc_ops.go:177–186`) never call the tracker. |
| Tracker correctness | Second flush on an unpromoted row fails and is swallowed (`internal/memory/promotion.go:236–245, 219–224`). |
| Phases | Light + REM only (`internal/memory/dreaming.go:108–201`). Both write; no Deep gate. |
| Promotion semantics | Mostly sets `promoted_at`/`promoted_to` markers. Summarized graph derivatives only if a summarizer is configured; the daemon doesn't configure one. |
| Partition safety | Topic-only grouping; mixed-partition groups are rejected with `ErrGraphForbidden` and the error is discarded (`dreaming.go:108–120,160–188`; `maintenance.go:331–348`). |
| Scheduling | Opt-in (`cfg.Extra.memory.dreaming.enabled`, default off), 6h `time.NewTicker` (`cmd/metiqd/dreaming_job.go:62–140`); clamp 1s vs comment 1m. `internal/cron/dreaming.go` is unused. |
| Diary | Deterministic, `narratives` forced on (`dream_diary.go:651–698`). Atomic insert + outbox; NIP-44 if an encryptor exists, else **cleartext** (`dream_diary.go:340–368`). Bypasses the outbox depth limit (`nostr_outbox.go:122–135`). |
| Operator RPCs | `doctor.memory.{dreamDiary,backfillDreamDiary,resetDreamDiary,resetGroundedShortTerm,remHarness}` implemented with confirmation-token gates (`cmd/metiqd/control_rpc_memory_maintenance.go`). |

## Recommendations
**Don't add a Deep phase, an LLM diary or a Dreams UI for OpenClaw parity**; the reference implementation no longer exists. Sequence instead:

1. **Fix the input pipeline (prerequisite).** Route recall evidence from the real retrieval seams into one long-lived tracker owned by the memory index, not a fresh `PromotionManager` per cycle (`hybrid_unified.go:263–271`). Candidates: `HybridIndex` unified query (`hybrid_unified.go:44–57`) and prompt recall (`memory_prompt.go:699–734`). Prefer signals that mean "used", such as items injected into the prompt or cited in a reply, over "returned", and use real relevance scores rather than `1/(rank+1)` (`promotion.go:175–193`). Flush on a write-count/idle trigger and on shutdown, not on a timer.
2. **Fix correctness bugs.** Nullable scan + surfaced flush errors (`promotion.go:231–250, 199–227`). Group Light/REM/harness by topic+partition and propagate errors (`dreaming.go`, `maintenance.go:331–348`). Refuse cleartext diary outbox writes, or keep them local-only (`dream_diary.go:340–368`). Enforce the outbox depth limit. Fix the interval clamp/comment. Delete or wire `internal/cron/dreaming.go`.
3. **Make explicit consolidation the primary workflow** (mirrors OpenClaw's replacement). Extend `doctor.memory.remHarness` into a partition-aware **preview → apply → rollback** planner that explains why each record qualifies, what apply would do (marker-only / revise / derive), and revalidates source revisions inside the graph transaction. Optionally add explicit session-transcript import into memory, as OpenClaw kept.
4. **Only then trial scheduled dreaming**, still opt-in, with metrics: accepted durable changes (excluding marker-only), recall-quality deltas, cost. If a bounded trial shows no value, retire the worker and keep explicit consolidation and diary reads.
5. If automation proves valuable, borrow OpenClaw's best idea: a **Deep-style write gate** that re-reads the live source and current graph head before promoting. Optionally add an LLM add/merge/supersede decision with append-only fallback. Do this under the memory-graph plan (`docs/plans/metiq-memory-graph-2026-12-24.md`), not as a separate subsystem.

## Preventive Measures
- Add an end-to-end test that runs a real `memory_search` / prompt recall → flush → dreaming cycle **without seeding `recall_tracking`** (current worker test seeds rows: `cmd/metiqd/dreaming_job_test.go:62–86`).
- Tighten `TestRecallTracker_DuplicateQueries` to assert exact counts across two flushes (`promotion_test.go:141–175`).
- Parity work should check that a mirrored surface still exists upstream and still delivers value before porting it; record the upstream commit in the parity matrix.
