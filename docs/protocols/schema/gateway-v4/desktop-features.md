# Generating the v4 desktop feature tables

From the repository root:

```sh
go run ./internal/gateway/protocol/contract/cmd/desktop-features
go test ./internal/gateway/protocol/contract -run '^TestDesktopFeatureRegistryMatchesDescriptors$'
```

The generator writes the [feature matrix](desktop-feature-matrix.md), the Linux
header under `apps/linux/src/client`, the Swift tables in `MetiqKit`, and
`apps/windows/Metiq.App/Gateway/DesktopFeatures.g.cs` for W5.3. The Go client
conformance CI lane runs the registry test and compares all four files byte for
byte. Commit the generated files with any source changes.

## Reading the tables

- Route, feature, method and event identifiers are stable strings, not ordinal
  values. The feature's method and event lists are **all required**, and a
  platform exception disables only the named platform. Protocol 4 and an allowed
  build alone are not sufficient: require advertisement on the current socket
  and the effective grant. A server denial always overrides client preflight.
- `operator` means an authenticated operator whose grant satisfies every
  descriptor scope in `allScopes`. Use the gateway's implications: `operator.write`
  satisfies `operator.read`; read and write both satisfy `operator.sessions.read`.
  Admin is not a substitute for unrelated scopes. `setup` uses the private setup
  listener, `separate-transport` is not a gateway grant, and `local` has no RPC
  predicate. A method descriptor is not proof of resource or event visibility.
- `baseline` uses W1.1's captured prior release `v0.1.0-alpha.11` for existing
  online behavior; this is not the first qualified desktop release. The registry
  tests require successful envelopes for baseline RPCs in both W1.1 builds.
  `qualified` is reserved for a later verified build. `planned` and `unqualified`
  have a **null** minimum build (an unsatisfiable gate, not an unbounded range).
  Planned registrations stay blocked even if a sibling row lands the handler.
  `local` describes client-owned functionality, with no daemon build required;
  it does not claim the UI or OS integration is implemented.
- Offline modes describe the intended behavior once separately qualified, not
  permission to persist data: `online` forbids queued writes, `snapshot` is a
  read-only saved projection, `pending-edit` needs explicit review on reconnect,
  and `outbox` is exclusive to receipted local turns. Cache-policy decisions,
  namespace isolation, and reconnect review still apply.
- Request definitions and required-params bits come from the curated v4
  `Request` rules. Event payload definitions come from `Event`; result bindings
  are explicit in the manifest because responses carry only a request ID.
  Tables include the referenced `$defs` closure. A missing definition means there
  is **no curated payload validator** for that binding, not that any payload is
  valid. Do not infer required fields or successful DTOs from capture examples.
  W1.1's README records evidence and known gaps. The connect handshake is
  transport-level and not part of the dispatchable method table.

### Memory graph record extensions

A daemon with an initialized memory authority sets `hello-ok.features.memoryHistory`
(the `memory.history` desktop feature). Ordinary `memory.get` is still advertised
without it, but `history: true` then returns `UNAVAILABLE`. History uses the same
exact record reference, revision check and line range as a normal read; it does
not restore erased content or grant access to another partition.

`memory.list` and `memory.put` still require a ready authority at startup. On a
socket advertising these methods and `memoryHistory`, `memory.list` supports
`order: "recent"` and `memory.put` adds the RecordDetail fields to its W9.5 record
summary. Neither discovery nor a history flag replaces the operator grant. The
manifest records this capability without qualifying a desktop UI build.

Omitted `order` is equivalent to `"lineage"`. Page size is not a selector;
changing it does not invalidate the cursor. Recent snapshots are newest first
(ties by ascending lineage ID), expire after 60 seconds and are bounded to four
per connection and 2,000 visible lineages each. A commit to the authority can
conservatively invalidate a recent cursor even if it did not change a returned
record. On `MEMORY_CURSOR_STALE`, discard the cursor and start a fresh read.

To add a feature, reference registered WebSocket methods and push events, or
explicitly list planned names and keep the feature blocked. Promote only when
its daemon contract and build are qualified; registration is not qualification.
The optional WhatsApp method catalog is derived from its adapter, but its
feature remains blocked pending positive evidence. W9.1 adds the `workspace`
route and phase-9 contracts here rather than adding generator branches.

### W9.7 daemon qualification

`v0.1.0-alpha.11.w97` is a source-built qualification candidate, not a release.

```sh
METIQ_W97_LIVE=1 METIQ_W97_EXPECT_BUILD=v0.1.0-alpha.11.w97 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w97' \
  bash scripts/client-conformance.sh go
```

The read-scoped connection subscribes before the write, rereads the inventory
and document after `canvas.update`, and verifies removal after `canvas.deleted`.
`board.get` exposes `canvasDocId` only for a canvas widget; its document still
requires a separate authorized `canvas.get`. HTML uses the exact daemon frame
URL, fetched without authorization headers. Session HTML is returned inline
and the unused preview lease is released. This qualifies the daemon contract,
not the platform web engines or accessibility.

### W9.8 daemon qualification

`v0.1.0-alpha.11.w98` is a source-built qualification candidate, not a release.

```sh
METIQ_W98_LIVE=1 METIQ_W98_EXPECT_BUILD=v0.1.0-alpha.11.w98 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w98' \
  bash scripts/client-conformance.sh go
```

The loopback provider invokes a real MCP SDK Clock-style tool whose descriptor
advertises `_meta.ui.resourceUri` and whose result has no link or embedded app.
The paired connection receives `mcp.app.viewCreated`, fetches HTML and the full
structured tool result, and exercises all six handle-scoped bridge methods.
A pending board view is read-only even on the write-scoped connection. An
interactive call cannot run before a one-shot approval appears in and is resolved
through `exec.approval.list`/`exec.approval.resolve` on the same connection.
This is real daemon and fixture-server wire evidence, not an upstream Clock,
a native UI-to-daemon test, or a remote transport result. GTK and macOS engine
checks are separate. On Windows, the interactive WebView2 fixture qualified
MCP startup with TCP TURN denied, browser-process exit, and private folder
cleanup (swarmstr-d24rl). See the Windows web component review for the scope.

### W7.1 daemon qualification

`v0.1.0-alpha.11.w71` is a source-built qualification candidate, not a
published release. Exercise the standalone daemon with:

```sh
METIQ_W71_LIVE=1 METIQ_W71_EXPECT_BUILD=v0.1.0-alpha.11.w71 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w71' \
  bash scripts/client-conformance.sh go
```

This verifies the schema and allowlisted read, read-only write denial,
`config.updated`, conditional conflict, secret preservation, deferred saves,
write-only credential CRUD and OpenAI reference association, and restart
preflight and scheduling acknowledgement. The configured Vault adapter
uses a disposable loopback KV fixture, not an OS vault or production
provider. The restart request is the last operation on the fixture daemon;
this gate does not claim that a supervisor relaunched it. Native tests cover
client-side draft review and the outbox barrier separately.

### W7.4 daemon qualification

`v0.1.0-alpha.11.w74` is a source-built qualification candidate, not a released
build. Run from the repository root:

```sh
METIQ_W74_LIVE=1 METIQ_W74_EXPECT_BUILD=v0.1.0-alpha.11.w74 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w74' \
  bash scripts/client-conformance.sh go
```

`TestDesktopTenancyLive` starts two standalone processes with separate relay,
state, workspace, provider, and paired device. It checks `users.self`, admin
role set/clear and list, denial to a non-admin, independent session catalogs,
foreign-token rejection, explicit agent selection and correctly bound chat
pushes. The separate role-ceiling tests verify effective grants and live
revocation. Providers are loopback fixtures. The optional `METIQ_W74_MACOS_PROBE`
adds real-daemon verification of the macOS workspace and encrypted outbox:
it rejects a stale draft after a profile switch, queues on both bindings,
and checks the resulting histories for crossed canaries. First build the
macOS test package using `swift test --package-path apps/macos --build-system
native`. Point `METIQ_W74_MACOS_PROBE` at an absolute executable that runs
`swift test --package-path <absolute apps/macos path> --build-system native
--skip-build --filter DesktopTenancyTwoDaemons` with the same scratch path
as the first build. The harness provides a private, disposable synthetic
credential file via `METIQ_W74_MACOS_FIXTURE`; the Swift test uses memory
vaults. GTK and Windows exercise desktop window transitions and outbox
namespaces against native fixtures.

`agents.list` reports the built-in `main` runtime when it has no authored row.
`sessions.create` binds the explicit agent only when creating the session.
An explicit `agent_id` in a gateway `agent` request is an assertion: a stale
assignment is rejected, not redirected. The receipted composer uses its
existing `agentId` assertion. Existing clients may leave the assertion absent.
`users.self` uses the authenticated pair's identity and never accepts a target
user. On WebSocket `users.list` and `users.setRole` require administrator scope;
non-WebSocket ACLs are unchanged.

### W7.6 daemon qualification

`v0.1.0-alpha.11.w76` is a source-built qualification candidate, not a published
release or a claim about alpha.11. It sorts after alpha.11 and before alpha.12.
The gateway advertises the existing linker-supplied daemon version in
`hello-ok`; an unstamped development build does not satisfy this minimum.

Run against a standalone daemon in the isolated live harness:

```sh
METIQ_W76_LIVE=1 METIQ_W76_EXPECT_BUILD=v0.1.0-alpha.11.w76 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w76' \
  bash scripts/client-conformance.sh go
```

The test verifies the hello build, health and usage replies, admin doctor
checks, scoped fixture artifact list/open/download, job list/get/status,
a manually triggered disabled fixture job and its retained run ID, ordered
cron tick/result events, and acknowledgement of the health/shutdown
subscription. It does not claim the one-shot boot health or shutdown event
was received, or replace the native fixture and feature-matrix tests.

### W9.9 daemon qualification

`v0.1.0-alpha.11.w99` is a source-built candidate, not a published release.
Use the standalone daemon harness with `METIQ_W99_LIVE=1`,
`METIQ_W99_EXPECT_BUILD=v0.1.0-alpha.11.w99` and the matching
`-ldflags '-X main.version=v0.1.0-alpha.11.w99'`. Set
`METIQ_W99_LIVE_ROOT` to an absolute, disposable directory outside the OS
temporary area to also verify managed worktree list, status and diff. The
harness isolates the daemon state, relay and provider, and removes its
fixture directory. The review reads use the paired non-admin operator.

`terminal.list` adds optional `encodings` and `user` fields for admin clients.
The terminal does not open unless `encodings` contains `base64`. A legacy
string stream is not a fallback. Upload is one request per regular file;
the desktop rejects files that cannot fit a single negotiated frame rather
than splitting them into unrelated staged files.

The live test verifies terminal connection overflow without dropping the
chat run; terminal resize, input and upload are observed by the shell;
reattach returns overlapped byte replay with an observable gap and close
emits terminal.exit. The native renderer-seam tests check the actual gap
marker, overlap trimming and byte preservation separately. The Windows
exception and manual G9 checklists are recorded with the platform reviews.

### W9.10 daemon qualification

`v0.1.0-alpha.11.w99.10` is a source-built candidate, not a published release.
The candidate sorts after W9.9 in SemVer; an identifier `w910` would sort
before `w99` and would incorrectly disable previously qualified review.
Use an absolute fixture parent outside system temporary directories: the
harness creates and removes a disposable Git repository and managed worktree
there. For example, run from the assigned checkout:

```sh
METIQ_W910_LIVE_ROOT="$PWD" METIQ_W910_EXPECT_BUILD=v0.1.0-alpha.11.w99.10 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w99.10' \
  bash scripts/client-conformance.sh go
```

The live harness checks non-admin list/status/paged unified patches, all four
admin scope denials, remove/snapshot/restore across a reconnect, garbage
collection, session-file listing (distinct from the workspace browser), and
read-only file content. The desktop's Changes tab never uses the browser
entries. The `session-touched-files` qualification does not qualify full
workspace browsing, preview tickets, or admin reveal. The admin feature
covers exactly the four lifecycle methods; it does not require branch
catalog access. The active list omits removed entries, so desktop removal
receipts expose the ID for a later restore. Confirmation dialogs, native
highlighting and no-write behavior are separate client evidence.

### W7.3 daemon qualification

`v0.1.0-alpha.11.w73` is a source-built qualification candidate, not a
release. The live harness runs the standalone daemon with isolated state,
a loopback Git repository, dependency download, and streamable HTTP MCP
server. It tests the Git install/update and plugin enable/load/remove
lifecycle, all three descriptor presentations, skill discovery and
dependency install, archive staging and verdicts, and MCP management.

```sh
METIQ_W73_LIVE=1 GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w73' \
  bash scripts/client-conformance.sh go
```

OAuth completion is the daemon's browser callback, not a desktop RPC.
`mcp.auth.start` returns a flow receipt; `mcp.auth.cancel` accepts the
server name and that receipt as `flowId`. The per-server
`mcp.authStatus` record identifies the flow and reports `pending`,
`completed`, `cancelled`, `failed`, or `expired`; this status is
separate from saved credential authorization. A returned terminal state
is never inferred from a browser launch or client-side deadline.
Browser PKCE/state values and tokens are not returned by status. The
desktop checks the authorization URL against the expected HTTPS
descriptor origin and supports launch only for local daemon profiles.
The live fixture drives the browser callback directly; it does not
launch a desktop browser or use a real identity provider.

A skill upload commit stages and scans an archive; it does not install a
skill. Skill dependency installation is a separate operation. Plugin
uninstall may delete a local source even when the response reports
`deletedFiles: false` (swarmstr-4z07b); the desktop confirmation and
receipt deliberately do not promise source preservation.

### W7.5 task and board qualification

`v0.1.0-alpha.11.w75` is a source-built qualification candidate. The live
fixture exercises task create/list/get/revision-checked edit/resume/cancel,
a read-only edit denial, a plan seeded through relay backfill, suggestions
accept/dismiss, and session board reads with plugin, HTML and canvas-doc
fixtures. It subscribes before reads and observes invalidations. The client
must never render board frame URLs or use view tickets for W7.5 cards.
MCP app hosting is deferred; the W7.5 UI only displays its placeholder.

```sh
METIQ_W75_LIVE=1 METIQ_W75_EXPECT_BUILD=v0.1.0-alpha.11.w75 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w75' \
  bash scripts/client-conformance.sh go
```

### W7.5 live subagent qualification

`v0.1.0-alpha.11.w75.1` adds three operator WebSocket methods. The parent
session ID is the logical session key (the parent the agent runtime uses),
not the physical conversation incarnation. A fresh `subagents.list`
returns only the selected parent's registry summaries. The existing
`task` lifecycle push invalidates this read; reconnect starts with an
acknowledged subscription and a fresh list. Both reads and lifecycle fanout
enforce parent-session visibility. A run is also bound to the parent
conversation incarnation captured when it spawned. Resetting or reusing a
key never adopts old runs; older registry records without an incarnation
remain available to the original agent tools but are not exposed here.

`subagents.steer` queues text at urgent (default) or normal priority.
`subagents.stop` acknowledges cancellation requested, not completed.
Both require a current run ID and generation and the parent's write
authorization. A stale generation returns the standard precondition
conflict details for `subagent:<run_id>`. These methods are not exposed
over HTTP /call or Nostr control, and do not admit response replay or
automatic mutation retry. Delivery retry/dismiss and session-wide abort are
different operations.

```sh
METIQ_W75_LIVE=1 METIQ_W75_SUBAGENTS_LIVE=1 \
  METIQ_W75_EXPECT_BUILD=v0.1.0-alpha.11.w75.1 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w75.1' \
  bash scripts/client-conformance.sh go
```

### W8.3 OS integration qualification

Status item, notification routing, app login, and the existing Quick Entry and
local service entry points are client-owned `local` manifest features. The
OS menu and notification navigation also use the existing baseline
`approvals-read`, `sessions` and `history` entries. No new RPC, event,
build floor or approval decision capability is introduced.

```sh
METIQ_W83_LIVE=1 METIQ_W83_EXPECT_BUILD=v0.1.0-alpha.11.w83 \
  GOFLAGS='-ldflags=-X=main.version=v0.1.0-alpha.11.w83' \
  bash scripts/client-conformance.sh go
```

The standalone daemon harness checks the approval subscription and current
snapshot, lists recent sessions and opens a fixture session's history. It
verifies that the daemon denies an approval read on a read-only connection.
This is gateway qualification, not interactive OS notification or tray
evidence. Native fixtures cover navigation payloads and read gates.

### MG3.3 memory graph

Discover `memory.graph.get`, `memory.graph.link.evidence`, `memory.link.put`,
`memory.link.remove`, and `memory.entity.resolve` from `hello-ok.methods`. These methods share the
same startup authority gate as `memory.list` and `memory.put`, and are
unqualified until the desktop's MG-C gate is complete.

A current record root identifies its current lineage node; history identifies
exact versions and within-lineage supersession edges. In the unrooted view,
filters select current lineages and their supported entities; link-type filters
select edges, not entity nodes. The traversal fan-out bound is per BFS frontier
node, not a paging limit. Paging counts logical entries, not the additional
`{kind,id}` endpoint stubs. Merge those stubs with full nodes by `(kind,id)`;
do not replace a full node with a stub.

Cursors bind graph selectors but allow a different page size, since that
does not change the snapshot. A store mutation or loss of visibility for a
retained entry invalidates it; newly visible entries wait for the next fresh
read. Edge provenance shows
up to 32 distinct authorized version IDs, ordered by ID, with
`evidence_count` and `evidence_truncated`. No edge is returned if any required
evidence is inaccessible. An entry that cannot fit in an otherwise empty
response returns `MEMORY_RESOURCE_LIMIT` rather than a cursor that cannot
advance.

For a stored link, call `memory.graph.link.evidence` with `{linkId, agentId?,
includeProposed?, limit?, cursor?}`. It returns `{items, nextCursor?}`. Each
item has `version_id`, `record_id` (the same immutable record version ID),
and `role`. Rows are ordered by `(version_id, role)`: a version with multiple
roles has one row per role, while `evidence_count` counts distinct versions.
The default limit is 50 (1–200); the frame budget can shorten a page. The
cursor starts at the first omitted row, shares the four-snapshot/60-second
connection-local quota, and permits changing the page size. A changed link
revision or endpoint, lost access, mismatched selector, or another connection
generation makes a continuation stale. A missing or inaccessible link gives
an empty initial page, with no cursor. Proposed links require the admin-only
`includeProposed` option. Projected `mentions` edges are not stored links.
