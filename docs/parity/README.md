# OpenClaw parity catalogs

The checked-in gateway and CLI snapshots are generated from OpenClaw's static
descriptor catalogs:

- `baseline.json` — frozen comparison commits and Git blob IDs, with explicit
  provenance limits for Hermes and the FIPS development pin.
- `gateway-method-parity.json` — advertised gateway methods plus Metiq's
  declaration status and family triage.
- `cli-parity.json` — top-level core/sub-CLI declarations and classifications.
- [`behavioral-gap-matrix.md`](behavioral-gap-matrix.md) — per-row dispositions,
  evidence limits, and the CLI registry audit. An `implemented` declaration
  in either snapshot is not a behavioral parity result.
- [`memory-feature-dispositions.md`](memory-feature-dispositions.md) — Phase
  1.10 behavior review and verification criteria for deferred memory features.

The human-maintained inputs are:

- `gateway-triage.json` — one classification and rationale for every gateway
  method group.
- `cli-classifications.json` — one classification for every CLI descriptor.
- `core-deviations.json` and `control-transport-deviations.json` — accepted
  architectural deviations.

Runtime config receipts intentionally differ from upstream transport receipts:
`config.put` preserves its event precondition but fences it against the accepted
projection of the local revision. Metiq's `mcp.put` and `mcp.remove` return a
local revision and projection state, not a guarantee of an `event_id` on
success. See the [config wire contract](../protocols/gateway-v4-client-contract.md#legacy-config-revision-preconditions).

Refresh from an OpenClaw checkout:

```bash
OPENCLAW_ROOT=/path/to/openclaw bash scripts/refresh-parity.sh
```

Verify that the checked-in output matches that checkout:

```bash
OPENCLAW_ROOT=/path/to/openclaw bash scripts/refresh-parity.sh \
  --openclaw-rev 6462ce248aba93d1c858816d05a02969c28e2b1c --check
```

The generator resolves `--openclaw-rev` (default `HEAD`) once and reads
committed blobs only; it ignores worktree edits. `--gateway-only` skips CLI
loading and generation. The generated snapshots record SHA-256 content
hashes for consulted sources; `baseline.json` records Git blob IDs.
It fails if a new descriptor lacks triage/classification or if a stale
classification no longer matches a descriptor. The Go verifier reads the docs
gateway snapshot directly; there is no verifier fixture copy to synchronize.

The checked-in CLI projection fixture was produced by OpenClaw's own
projection functions (private QA enabled to include all declared rows).
Node is optional and used only to independently reproduce that fixture:

```bash
node cmd/paritygen/testdata/project-openclaw.mjs /path/to/pinned/openclaw \
  | diff - cmd/paritygen/testdata/openclaw-6462ce248-cli.json
OPENCLAW_ROOT=/path/to/pinned/openclaw go test ./cmd/paritygen/...
```
