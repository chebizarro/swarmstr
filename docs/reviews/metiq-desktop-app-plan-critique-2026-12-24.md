# Critique: Metiq Desktop App plan (2026-12-24)

## Scope

Reviewed `docs/plans/metiq-desktop-app-2026-12-24.md` against the generated plan in `prompt-exports/oracle-plan-2026-12-24-015334-untitled-chat-90609a-1731.md`, the user decisions, `AGENTS.md`, and spot-checks of the four named seams. Severity: **blocking** (must change before the affected row is claimed), **should-fix**, **minor**.

## Findings

### A. Code contradicts the plan

**1. Blocking: config commits already restart the daemon on their own.** `commitRuntimeConfigMutation` calls `scheduleRestartIfNeeded` (`cmd/metiqd/control_rpc_config.go:82`). That function pushes onto `restartCh` with a 500 ms default delay (`cmd/metiqd/main.go:8453-8466`). So `restart_pending: true` means a restart is already queued, not merely suggested. DD5 ("Show `restart_pending` separately. Do not restart automatically") and W7.1 ("never auto-acted on") misread this. A restart in the middle of a drain also turns in-flight outbox rows into `ambiguous`.
*Change:* in the DD5 Safe config write row, add: "`config.desktopPatch` takes `restart: "defer" | "schedule"`; desktop sends `defer` and offers an explicit **Restart Daemon** action. Legacy writers keep scheduling." Add `TestDesktopPatchDeferRestart` to W3.2. In DD4 Pending edits, require that all config pending edits for a binding go out as **one** patch.

**2. Blocking: the setup process does not exit after activation, and pairing cannot happen on the setup listener.** `runFirstRunOnboarding` serves only `onboardingMethodNames` with `ExactMethods: true` (`first_run_onboarding.go:141-143`). After `setup.activate` it shuts that listener down and returns into normal startup in the same process (`main.go:555`). Normal startup binds the configured gateway address (default `18789`), not the OS-assigned setup port. DD3's sequence "pair explicitly, shut the temporary process down" therefore has no listener to pair against and no defined endpoint.
*Change:* W2.1 adds a second handoff frame: "normal gateway ready + bound endpoint", sent after activation. Pairing uses that endpoint. Add a desktop-mode flag that exits cleanly after the app signals that pairing is done. Add a conflict case to G2: the configured port is already taken by an unmanaged daemon.

**3. Should-fix: the state location cannot be set explicitly.** The lock and state directory come from `daemonservice.StateDir(os.UserHomeDir())` (`main.go:503-507`). On Unix, `Spec` has no state home (`internal/daemonservice/service.go:45-56`). DD3's "explicit bootstrap, config and state location" and the "externally provisioned … isolated state homes" rule both assume a flag that does not exist.
*Change:* reword DD3 to say the temporary daemon and the service share the per-user state directory, and the state lock guarantees they never run together. Drop "state location" from the temporary-daemon bullet. Either add a `--state-dir` work item or state that additional instances need separate OS users.

**4. Blocking: `chat.submit`'s `agentId` has no admission behaviour to reuse.** The `agent` case ignores `req.AgentID` and picks the runtime with `sessionRouter.Get(req.SessionID)` (`control_rpc_agents.go:47-60`). If the session lookup returns not-found, the handler silently takes the stateless, no-transcript path (`:98-107`).
*Change:* in the DD4 `chat.submit` row, either drop `agentId` or define it as an assertion: reject with `agent_mismatch` if it differs from the session's active agent. Also add: "an unknown session is `rejected: session_not_found`, never the stateless branch."

**5. Blocking: crash reconciliation has nothing durable to match on.** Run IDs are `run-<UnixNano>`, created in the handler and recorded only in the in-memory `agentJobs.Begin` (`control_rpc_agents.go:90-91`). "Same run ID in admission or transcript records" therefore exists only if W4.3's transcript correlation lands, but W4.3 depends on W4.2, and W4.2's done-when already requires `TestChatSubmitCrashAfterClaim`.
*Change:* the claim record assigns the run ID before launch and passes it into `launchManagedRun`. Move "the durable user transcript entry carries the client message ID" from W4.3 into W4.2.

**6. Should-fix: macOS reconnect gives up.** `GatewayConnection.reconnect` stops after six attempts (`GatewayConnection.swift:173-192`). With offline-first, a queued outbox then never drains without user action. Neither document covers this.
*Change:* DD1 Ownership: every platform's context reconnects with capped exponential backoff and no attempt limit for transport failures. OS network-change events reset the backoff (`NWPathMonitor`, `GNetworkMonitor`, `NetworkInformation.NetworkStatusChanged`); these are events, not polling. Add the test `ReconnectResumesAfterNetworkEvent` to G5.

### B. Section 9 deviations

**7. Should-fix: `pending_edit` cannot render forms offline.** The `snapshot.kind` enum is `sessions | history | tasks | config`. It has no entry for `config.desktopSchema` or for the agent catalog, but an offline config form needs the schema and a task edit (`assigned_agent`) needs the agents list. The plan also leaves open: whether pending edits exist when offline storage is off, what happens to an edit whose schema field later becomes managed, sensitive or removed, and whether a target can have more than one draft.
*Change:* add `configSchema` and `agents` to `snapshot.kind`. Allow one `pending_edit` per `(kind, target_lookup)` and merge later edits into it. Pending edits require offline storage to be enabled for the binding. A field whose schema changed becomes `failed: schema_changed`.

**8. Should-fix: W6.4 is in the wrong phase.** Its done-when needs the settings editor, the conflict flow (`ConfigEventDuringEdit`, W7.1) and the task editor (W7.5), which only arrive in phase 7. Section 8 admits it crosses phases.
*Change:* split W6.4. W6.4a is the store table and state machine (deps W6.1, W3.2, W3.4). W7.7 is the pending-edit UI and review prompt (deps W6.4a, W7.1, W7.5). `PendingEditNeverAutoApplies` moves to G7.

**9. Should-fix: turning the cache on by default for every `local` profile goes too far.** `local` means loopback, not "the same OS user's daemon". The daemon may run as `NT SERVICE\Metiqd`, or as another user on a shared machine, so the plan's justification ("local transcripts already sit on the same disk") does not hold for those profiles.
*Change:* preselect offline storage only for the desktop-managed instance (the service association in app-local metadata). Every other profile gets the explicit choice.

**10. Should-fix: the nostrc-via-P/Invoke rule commits unbuilt, unscheduled work.** No row builds the adapter. nostrc's Windows validation builds Grotto with MinGW only. A P/Invoke binding needs a pure C ABI with explicit free functions (no GLib, no CRT ownership crossing the boundary) and libraries packaged in the MSIX.
*Change:* reword DD1 as "preferred, subject to a qualification: nostrc's Windows CI builds `nostr`, `nip44`, `nip59` and `nip46` as MSVC-loadable DLLs with a documented ownership ABI." List the adapter under Non-goals.

**11. Should-fix: gate content was lost in the 35-row expansion.** None of these export or G-gate items appears in any row's done-when: two users and two daemons with cross-context denial, and a failed durable commit (export row 3; W7.4 covers only the client side); real launchd/systemd supervisor runs and a service conflict (row 2; W2.4 covers Windows only); narrow-window and GTK keyboard/screen-reader checks (row 5); download cancellation (row 6); live smoke per page and stale approvals (row 7); "Quit leaves the daemon running" (row 8); "existing suites pass unchanged" (row 1). Because Beads closes rows, not gates, these will be dropped.
*Change:* add each item to the matching W row (W3.2/W3.6, W2.4 plus a new W2.5 "Unix supervisor live check", W5.1, W6.5, W7.1–W7.6, W8.6, W1.1). Alternatively add one "Gate G*n* closure" row per phase whose done-when is the full gate text.

**12. Minor: missing or extra dependencies.** W8.3 shows local service status but does not depend on W8.1. W8.2 presents the storage notice during pairing but does not depend on W6.1. W5.4 depends on W5.3 (XL), so `wss` on Linux and macOS waits for Windows. That is acceptable under the parity rule, but say so in §8.

### C. Under-specified or not required

**13. Should-fix: W5.6 links libraries nothing uses.** The only Nostr-facing Linux code is relay chat (off by default) and the signer panel. Linking `nostr-gobject-1.0` and `nostr-gtk-1.0` statically with no consumer is not required, and GType/GResource static linking is unqualified.
*Change:* "link each nostrc module only with a named consumer in the same row." Keep `nip46` and `grotto-panels-0` for the signer panel, and defer the rest to the rows that render Nostr content.

**14. Should-fix: the SQLite requirement is vague.** "Use a SQLite build that includes the 2026 WAL-reset fix" names no version. GRDB links the system `libsqlite3` by default, and distro SQLite may be older.
*Change:* pin a minimum SQLite version, add a runtime `sqlite_version()` check that refuses to open the store otherwise, and bundle SQLite on macOS and Windows.

**15. Minor: the receipt store has no growth bound.** "No TTL" plus "per-principal quota" does not say whether the quota limits rate or total rows.
*Change:* the quota limits unresolved claims. Settled claims shrink to `(subject, message_id, digest, state)` tombstones.

**16. Minor: the live provider check cannot be cancelled.** It runs a real completion with no cancellation path.
*Change:* in DD3, cancelling the wizard cancels the `setup.verify` context. A cancelled check returns `failed: cancelled` and is never cached as `passed`.

## Questions that change design or ordering

1. **Restart policy (finding 1):** should desktop config saves defer restarts? The answer decides the W3.2 contract and how pending edits are batched.
2. **nostrc on macOS:** does "reuse nostrc's C primitives" also mean replacing `MetiqIdentity` (Dec-D9) with nostrc through a C module? If so, a macOS row is added and Dec-D9 is amended.
3. **Users versus devices:** roles resolve by "authenticated subject", which is a paired device. Do several devices map to one user profile (linking flow, who approves it), or is one device one user? This decides W3.6 and the W7.4 UX.
4. **Pending edits with storage off:** should edits still be held in memory (lost on Quit), or be unavailable? See finding 7.
5. **Windows toolkit (plan Q1):** keep it blocking for W5.3, which is on the critical path.

## Recommendations (priority)

Fix 1, 2, 4 and 5 before claiming W2.1, W3.2 and W4.2. Apply 7, 8 and 11 before Beads issues are created from §7. The rest can be folded into the row text.
