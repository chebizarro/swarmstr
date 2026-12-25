# Metiq Parity Round 3 + Native Platform Experience: Plan

## Goal
Bring Metiq (swarmstr, Go daemon `metiqd` + CLI `metiq`) back to parity with the current openclaw, codex, claude-code and hermes-agent references, current NIPs and FIPS v0.6.0. In the same round, deliver a first-class native experience: a native GTK4+libadwaita Linux app (C, with Vala bindings where useful), a native Swift macOS app, each with its own native v4 gateway client held to one shared, versioned client contract (D1, amended 2026-12-18), and a one-shot installer for every supported platform.

## User decisions (Phase 1.5)
- **Baseline:** pull all references to latest.
  - Pulled: claude-code `dc2e70d` (2026-12-17), codex `3acc7769ec5` (2026-12-18).
  - FIPS comparison baseline: published `v0.6.0`, peeled commit `adff28a104951e4aa68809ae07cf960a15831183` (2026-12-21); see `docs/parity/baseline.json` for the annotated tag object and tree blobs. Historical only: the December 18 snapshot used `d4555487` (`0.6.0-dev`).
  - openclaw *(refreshed 2026-12-18)*: `/Users/bizarro/Documents/Dev/openclaw` is now a shallow clone of `github.com/openclaw/openclaw` at `6462ce248aba93d1c858816d05a02969c28e2b1c` (2026-12-18). It has no history, so comparisons are by content. The first pass used `a06612710e6` (2026-10-08); the "Delta refresh" notes throughout this plan record what changed.
  - nips *(refreshed)*: local `master` at `5478be7` is upstream through `6de9d24` (2026-12-16), plus the local NIP-BRO-01 commit on top. Every NIP commit this plan cites is present.
  - hermes-agent-main is a zip extract with no git SHA.
- **Linux UI:** a fully native GTK4 + libadwaita app (native chat, sessions and approvals) that talks to metiqd over the WS gateway. It is not a Tauri or WebKit shell.
- **Native language and shared core:** Swift (macOS) and GTK in C/Vala (Linux).
  - The original choice was a Go client core exported through cgo `-buildmode=c-archive`.
  - **Amended 2026-12-18 (D1):** after the investigation in `docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md`, the apps implement the gateway client natively and share a contract and conformance suite instead of Go code.
- **Native v1 scope (all selected):**
  - daemon lifecycle (launchd/systemd) and tray/menubar
  - chat with streaming and a sessions sidebar
  - exec approvals as native notifications and dialogs
  - Nostr identity and key management (NIP-46 bunker, Keychain/libsecret)
  - local node capabilities (camera, screen, voice, canvas)
  - remote gateway connection over Nostr/FIPS
- **Reuse nostrc:** reuse `nostrc` (`/Users/bizarro/Documents/Projects/nostrc`): Grotto (NIP-55L signer), Groundhog (GTK messenger), and the C Nostr primitives.

## How to use this plan
- **Work state lives in Beads.** Create one `bd` parent issue per phase and one child issue per Execution Index row (§9), and add the listed blocking dependencies. Link newly verified gaps with `--deps discovered-from:<id>`.
- **Phase gates (☐) are document acceptance gates, not a tracker.** Neither the generated parity catalogs nor this document is a second tracker.
- **Line references are a December 2026 baseline.** Re-locate each symbol before editing; do not assume a line number is still current.
- **The AGENTS.md Nostr guardrails are binding** for every phase: event-driven subscriptions, no polling or sleeps, no timeout-as-completion, EOSE-aware backfill, OK/CLOSED/AUTH handling, dedup by event ID, NIP-11/NIP-65 checks, and event-driven tests.
- **Evidence:** Appendix A holds the curated audit findings (file:line) that each phase builds on.

## 1. Summary

Refresh the upstream evidence first, then close verified compatibility gaps in independently releasable workstreams.

- **Authority.** The daemon stays authoritative for sessions, tool policy, approvals and execution.
- **Native clients.** GTK (C/GLib) and Swift each implement gateway v4 natively. No Go is linked into either app. One Metiq-owned contract (schema, signing vectors, behaviour traces and a live-daemon gate, 6.2) keeps them and the Go CLI client in step. They use v4 over local WebSocket, or authenticated WebSocket over FIPS for full remote operator and node access.
- **Remote chat over relays** is a separate, event-native, NIP-17/NIP-44 encrypted surface. It is not a tunnel for arbitrary gateway RPC.
- **Delivery.** Ship `metiq` and `metiqd` together on Linux, macOS and Windows (amd64 and arm64), with native desktop apps on Linux and macOS, signed artifacts on all six targets, and one-shot installers backed by a real release pipeline.

**Baseline caveat.** No fresh upstream checkout or test run backs the compatibility claims in this document. The December findings are a baseline, not a current compatibility claim; Phase 0 freezes the comparison point.

## 2. Current-state analysis

The August plan (`docs/plans/parity-plan-2026-08-31.md`, 29/29) delivered durable checkpoints and subagent records, policy enforcement, provenance, typed provider streaming and FIPS sidecar integration. Several August items shipped only part of their original scope. Extend those implementations rather than restarting them.

| Area | Existing flow and ownership | What blocks this round |
|---|---|---|
| **Parity catalogs** | `scripts/refresh-parity.sh` runs `cmd/paritygen`. `generate` reads openclaw descriptor sources, joins them to `methods.SupportedMethods()` and human triage, and writes the gateway and CLI catalogs plus the daemon core-method fixture. `--check` compares bytes. | The CLI marker moved, so `--check` fails (`marker "const coreCliCommandCatalog" not found`; upstream now has `src/cli/command-catalog{,-types,-policies}.ts`). The parser can mistake nested names for rows. Source files come from the working tree while metadata comes from `HEAD`. Catalog presence does not prove dispatch, permission checks, client compatibility or working CLI behaviour. Several apparent gaps already have explicit divergences in `gateway-triage.json`. |
| **Runtime and providers** | `agentRunController` resolves runtime, session, memory and prompt. `launchManagedRun` tracks daemon-owned goroutines. `runAgentTurnWithFallbacks` calls `ProcessTurn`, applies the commitment guard and persists terminal telemetry. `EventStreamingProvider` already normalizes provider events, with legacy adapters in `provider_stream.go`. Gateway chat has its own `ChatStream` lifecycle. | Thinking choices collapse into a budget. Responses maps any positive budget to `medium`. Anthropic emits reasoning deltas, but the converters do not replay signed blocks. Responses already has `PreviousResponseID` and transport state, so inspect its actual continuation before declaring it absent. Provider `End` is not a turn terminal event. Gateway v4 consumers must not depend on internal `chat.chunk` or `turn.result`. **Security bug:** `internal/agent/chat_anthropic.go:200-204` dumps the raw request and response to `/tmp/strand-api-debug.txt`. |
| **Memory and context** | `GenerateCompactionSummary` sanitizes history, groups tool exchanges, chunks summaries and performs classified overflow retries. Turn admission uses a separate pressure estimate. `CompactMemoryIfDue` evaluates store policy and state; `startMemoryMaintenance` calls it at boot and from a ticker. | The trigger and planner use different window assumptions (100k at `cmd/metiqd/main.go:4804` vs 128k at `session_memory_compact.go:62`). A write threshold exists as a decision rule, not a notification. Startup, daily maintenance, suspend/resume and successful store mutations need explicit scheduling and ownership. |
| **Multi-agent** | `applySessionsSpawn` writes lineage, begins an agent job and launches via the daemon controller; its finalizer updates the durable subagent registry. `internal/agent/subagent` also has a typed orchestrator. `internal/acp.BackendRuntime` defines session and turn contracts independently of Nostr ACP delivery. | Typed orchestration is not on the live path. Local child control and editor stdio ACP are separate missing surfaces. Nostr ACP already owns remote task IDs, authenticated senders, terminal transitions and pipelines; editor ACP must not replace that path. |
| **Channels and extensions** | Configured `sdk.ChannelPlugin` instances produce `ChannelHandle`s; optional interfaces and capability declarations govern features. `DraftStreamController` already supports edit, receipt, thread-receipt and deletion shapes. Claude hook translation dispatches sandboxed command hooks. The MCP manager owns live client sessions and capability snapshots; `sse` and `http` both select Streamable HTTP. | The draft controller has no production caller. It may finalize while a flush is in flight, mark a preview created without an editable ID, and truncate final output to the preview cap. Capability assertions alone do not prove real behaviour. Hook mapping, skill policy and MCP transport/callback coverage are incomplete. |
| **Policy and secrets** | Existing permissions and sandbox selection govern tool execution. `CheckPolicyConformance` is a read-only config projection, not an enforcement probe. Secret references and snapshots already exist; platform keychain integrations invoke helper executables (`security`, `secret-tool`). | No OS-native enforcing backends, and `internal/policy/conformance.go:121` recommends a seatbelt driver that does not exist. Availability checks are not truthful. Provider errors and logs need a redaction boundary (see the Anthropic dump). |
| **Gateway and clients** | `protocol` owns v4 frames and negotiation. `ws` sends the challenge and verifies device signatures with v3, then v2 for compatibility. `gatewayWSCall` is private, requests one result and discards pushes. The Web UI already has a long-lived client. Node reconciliation computes commands against pairing and allowlists; daemon dispatch sends `node.invoke.request` and receives progress and results. | Native clients need a reusable connection owner, scoped subscribe/reconcile behaviour, secure credential storage, and node handlers that enforce permissions at invocation time. `Reconcile` is not itself an admission gate: for an unfamiliar node its result can contain commands while pairing is pending. |
| **Nostr and FIPS** | Nostr control is signed plaintext request/reply, with no v4 subscriptions and no secret-store methods. FIPS app framing carries DM/ACP (port 1337, `fips_identity.go:21`) and control (port 1338, `fips_control.go:48-87`) on separate TCP ports. `FIPSTransport` primes `<npub>.fips` DNS and verifies deterministic IPv6 derivation. `FIPSListener` resolves the authenticated sender identity independently of payload claims. | Neither existing transport is a remote native streaming surface. FIPS v0.6 changes the sidecar integration, not Metiq's frame or advert version. `ParseFIPSAdvertEvent` parses shape only; a separate admission helper verifies identity, signature and future skew, so do not treat a parsed event as trusted. |
| **Lifecycle and delivery** | `daemon_cmd.go` supports PID-based process control, but service install/uninstall are stubs (`:277-310`). `install.sh` and `install.ps1` download a raw daemon, not a verified CLI/daemon pair. | `cmd/metiq/daemon_cmd.go:216` uses `syscall.SysProcAttr{Setsid: true}` in an untagged file, so `GOOS=windows` builds of `metiq` cannot compile. CI never builds Windows (`ci.yml:75-84`). There is no signed binary release producer and no native packaging. Installers, updater and docs disagree on repository identity. |

**Baseline to preserve:**
- The August snapshots record openclaw `c7cf49ec…`.
- The December audit first used openclaw `a06612710e6` (2026-10-08), then re-audited against `6462ce248` (2026-12-18). The current comparison point is `6462ce248`.
- Codex `3acc7769ec5`.
- Claude Code `dc2e70d`. That checkout has public docs, plugins and changelog only, no runtime source, so claude-code comparisons rest on hook names, plugin formats and the changelog.
- FIPS `v0.6.0` at `adff28a104951e4aa68809ae07cf960a15831183`, the published comparison baseline, not a live interoperability result.
- nostrc `f6b9e0995`.
- Hermes: a ZIP with no commit.
- NIPs: `5478be7` (upstream through `6de9d24`), with the local NIP-BRO-01 commit kept separate.

Verify exact commits, tags, dates and the archive hash in Phase 0. Do not infer freshness from these labels or from the stale method counts. Handler registrations, wire payload fields, feature gates and test entry points that were not read in full are validation inputs, not established facts.

## 3. Decisions

The [December 24 desktop plan](metiq-desktop-app-2026-12-24.md#amendments-to-earlier-documents)
amends Dec-D3, Dec-D8, Dec-D9 and Dec-D10, and supersedes Dec-D7.
Dec-D1, Dec-D2 and Dec-D5 remain in force, as does CLI setup compatibility.

### D1 — Client boundary *(was Open Question 1; amended 2026-12-18)*
- **Desktop apps implement gateway v4 natively.**
  - Linux: C/GLib with libsoup3, json-glib or jansson, libsodium, and nostrc for the Nostr side.
  - macOS: Swift with `URLSessionWebSocketTask`, `Codable` and CryptoKit.
  - Neither app links Go. This amends the Phase 1.5 choice of a shared cgo c-archive; evidence is in `docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md`.
- **Drift is prevented by contract, not shared code.** The contract is a Metiq-owned versioned schema, byte-exact v3 signing vectors, deterministic behaviour traces and a live-daemon conformance gate (6.2). Every client, the Go CLI included, must pass it.
- **`pkg/metiqclient` stays** for the Go CLI (2.2b) and in-repo Go consumers.
  - Keep `internal/gateway/protocol` internal.
  - Expose client-owned value types.
  - Share the v3 signing routine inside the module.
- **Rationale:**
  - The apps are already thin clients of a Go daemon (local or FIPS WS). An in-app Go runtime would only re-implement the client side of a small wire protocol. The operator slice is 3 envelopes, a 3-message handshake, one signing preimage, and about 7 methods plus the `chat` event.
  - An in-app Go runtime would also add:
    - one-Go-runtime-per-process exclusivity;
    - signal-handler and crash-reporter coexistence;
    - callback thread marshalling;
    - per-arch cgo builds and `lipo`;
    - tens of MB per arch;
    - a C ABI and race harness, estimated at 1,650–3,300 lines.
  - Nothing the apps need is Go-bound:
    - FIPS remote is a TCP6 dial through the host FIPS interface;
    - there is no Go node client to inherit;
    - relay chat is covered by nostrc on Linux.
- **Reopen D1 only if all three hold:**
  - a committed feature on several supported targets shows that shared Go materially reduces defects or cost;
  - an out-of-process boundary (a helper or daemon API) cannot meet a documented requirement;
  - an in-process prototype passes packaging and lifecycle tests.
  
  A new platform or a larger method catalog is not by itself a trigger.
- **Note:** the module path is the bare `metiq` (`go.mod:1`), so `pkg/metiqclient` is not `go get`-able externally. That is acceptable, because its only consumers are in-module.

### D2 — Identity and credential storage *(was Open Question 2)*
- Keep gateway Ed25519 device identity, gateway tokens and the Nostr signing identity separate.
- Store device keys and tokens in Keychain (macOS) or Secret Service (Linux). Never use a SQLite fallback.
  - This rejects openclaw's `DeviceIdentitySQLiteStore.swift` approach, because plaintext-at-rest device keys widen the blast radius of a stolen profile directory.
- Nostr signing:
  - Prefer Grotto's NIP-55L signer (`org.nostr.Signer`) when selected on Linux.
  - Offer NIP-46 on both platforms.
  - Support explicitly selected local Nostr keys in the OS vault.
- Pairing an operator or node, approving a Nostr signer operation, and granting daemon execution permission are three independent decisions.

### D3 — Remote gateway transport *(was Open Question 3)*
- **Dec-D3 amended (DD2):** use authenticated v4 over system-PKI `wss` or verified FIPS WS for full remote gateway access. The relay-chat contract is unchanged; these are separately paired transports with no silent fallback.
- Use Nostr for authenticated, scoped discovery and for encrypted asynchronous chat.
- Do not:
  - extend signed plaintext control,
  - carry arbitrary RPC in relay events,
  - put WS frames inside ACP framing.
- The app distinguishes remote chat from full remote control and never downgrades between them silently.
- **Rationale:** relays cannot provide ordered, low-latency, bidirectional RPC with the push semantics v4 depends on, and tunnelling RPC through relays would violate the "no RPC abstractions over Nostr" guardrail.

### D4 — Release identity *(was Open Question 4; corrected against code)*
- **What the code shows:**
  - The only hosting remote is `github.com/chebizarro/swarmstr` (`git remote -v`).
  - `scripts/install.sh:31` defaults to `metiq/metiq`, `internal/update/checker.go:17` uses `metiq-org/metiq`, and docs use `your-org`.
  - There is no evidence that either `metiq` org exists or that anyone holds signing authority there.
- **Decision:**
  - Introduce one release-identity constant: owner/repo, manifest URL and public-key set.
  - Have the installers, the updater (`internal/update/checker.go`) and the docs consume that constant.
  - Default it to the repository that actually publishes signed releases.
  - Use `chebizarro/swarmstr` unless a `metiq` organization is created and verified first. See Open Question Q1.
- **Rules:**
  - Before the first publish, verify tag, release and signing authority on the chosen owner.
  - If authority is unavailable, block the public release rather than shipping with mixed owners.
  - Change the updater default and official docs atomically with the new release channel.
  - Keep enterprise mirrors explicit and subject to the configured trust root.
- **Correction:** the `context_builder` draft assumed `metiq/metiq` was the established default. Code shows it is only an unverified installer string.

### D5 — Linux desktop packaging *(added; refined by critique #7)*
- **Package formats.** Ship native `.deb` and `.rpm` packages (amd64, arm64):
  - `metiq` (CLI and daemon);
  - `metiq-desktop` (the GTK app), which `Depends:` on `metiq` at the same version;
  - plus a tarball for other distros.
- **System dependencies:** GTK ≥4.14, libadwaita ≥1.5 and GLib ≥2.80.
- **Supported distros:** Ubuntu 24.04+, Debian 13+ and Fedora 40+. Debian 12 and Ubuntu 22.04 are excluded by the GTK and libadwaita minimums; they still get the CLI-only install.
- **nostrc is not in distro repositories.** The release job builds a **pinned nostrc commit** and links the needed libraries (`libnostr`, `nostr_json`, `nostr-gobject-1.0`, `nostr-gtk-1.0`) **statically** into `metiq-desktop`, with license attribution in the package.
- **Grotto** (the `org.nostr.Signer` NIP-55L provider) is a `Recommends:` dependency, not a hard one. The app works with NIP-46 or a vault key when Grotto is absent.
- **Flatpak is deferred.**
  - A sandboxed app cannot install or supervise a host systemd user unit, or reach the host `metiq` CLI, without `flatpak-spawn --host`. That defeats the sandbox and the v1 lifecycle scope.
  - nostrc's Flatpak manifest (`gnome/groundhog/packaging/flatpak/org.nostr.Groundhog.yml`) remains the template for a later remote-only Flatpak profile.

### D8 — First-run local trust *(added; critique #2 / Q-C)*
- **Dec-D8 amended (DD2):** save the profile row only after the returned device token is stored in the vault. Never offer remote profiles local trust, local-file import or managed onboarding, including forwarded endpoints used remotely.
- **Problem.** Native apps need an authorized operator connection, but pairing approval itself needs an already-authorized operator.
- **Decision:**
  - On a fresh local install, the app reads the existing shared gateway token (`gateway_ws_token` bootstrap config) from the daemon's `0600` state/config file. It can do this because it runs as the same UID.
  - It uses that token **once**, over loopback, to connect as operator and complete `device.pair.*` for its own Ed25519 device identity.
  - From then on it uses the issued device token (`HelloAuth.deviceToken`) stored in the vault.
- **Why this design:**
  - It reuses the existing auth order (shared token, then device token, at `ws/runtime.go` `evaluateAuth`). It adds no new trust mechanism and no same-UID auto-approval.
  - The token never leaves the machine.
- **Comparison with openclaw @`6462ce248`** (`docs/gateway/pairing.md` §"Silent local pairing"):
  - openclaw silently auto-approves first-time device pairing from any loopback source, including SSH port-forwards (`gateway.nodes.pairing.autoApproveLocal`, default on).
  - Metiq deliberately does **not** adopt that. A port-forward makes "loopback" a weak trust signal. The same-UID `0600` token read is the stricter equivalent.
  - The divergence is recorded in `gateway-triage.json`.
- **Constraints:**
  - Remote profiles never use this path. They pair through an already-authorized operator (CLI `metiq nodes|devices approve`, the web UI, or another paired app), **or** through a single-use setup code *(delta)*:
    - Implement upstream's `device.pair.code` and `ConnectParams.auth.bootstrapToken`. The code is single-use, expires after 10 minutes, is issued by an authorized operator, and is shown as text or QR (reference: openclaw `src/pairing/setup-code*.ts`, `src/infra/device-bootstrap.ts`).
    - A bootstrap token pairs exactly one device with the scopes the issuing operator chose. It never grants more.
  - If the token file is unreadable or absent, the app shows the `metiq devices approve <id>` instruction and waits on the pairing event. It does not fall back to anything else.

### D9 — Key custody and vault split *(added; critique #1, #3 / Q-D)*
- **Gateway device key (Ed25519):**
  - Generated, stored and used natively:
    - macOS: CryptoKit `Curve25519.Signing` plus Keychain.
    - Linux: libsodium plus libsecret.
  - The native client (6.6) signs the v3 payload itself. The 6.2 vectors check the result.
- **Gateway device token:** stored in the native vault and read by the native client for `connect` only.
- **Nostr signing (relay chat, 6.5):**
  - **Linux:** NIP-55L through nostrc's signer client (Grotto), NIP-46 through nostrc's client, or a vault-held local key used by nostrc in-process.
  - **macOS:** NIP-46, or a Keychain-held local key, through the Swift library to be qualified in W5.7 and adopted in W5.8 (Dec-D9 amended by DD1). Keychain custody is unchanged.
  - **Remote keys:** with NIP-46, the remote bunker holds the user key and only the client connection secret is in the vault.
  - **Local raw nsec:** loaded only if the user explicitly selects a local key. It is held in memory only for signing and zeroed on close.
- **Daemon/CLI vault backends (4.2):**
  - **Linux:** a pure-Go Secret Service D-Bus client, so builds stay `CGO_ENABLED=0`.
  - **Darwin:** keep the `security` helper in the daemon (headless, cross-compiled, `CGO_ENABLED=0`), but pass secrets via stdin, never argv.
  - Native Keychain access happens in the Swift app.
  - This corrects the draft's "Security framework from Go", which would need cgo on darwin builds that `ci.yml:85` cross-compiles from Linux.

### D10 — App-first install, bundling, and version skew *(added; critique #8 / Q-B)*
- **Dec-D10 amended (DD3, DD7):** plan an MSIX with matching signed CLI and daemon helpers. Limit desktop management to one local instance per OS user; Windows uses the planned current-user task backend (W2.4), without changing SCM behavior.
- **Desktop packages ship a matching daemon and CLI.**
  - **Bundled is not running.** A profile that uses only relay chat or a remote gateway (WSS or FIPS) never needs the local `metiqd` running, and never starts it implicitly (7.5).
  - Linux `metiq-desktop` depends on `metiq` at the same version.
  - The macOS `.app` embeds signed `metiq` and `metiqd` in `Contents/Helpers`.
- **App-first install on macOS.** On first run with no installed generation, the `.app` runs its embedded `metiq self-install`. That uses the same staging, activation and rollback code as 8.4 and installs into the per-user prefix.
- **"Verified" CLI path** (for 7.5):
  - macOS: code signature with the same Team ID.
  - Linux: the package-owned `/usr/bin/metiq`, or the installer's active-generation launcher. Anything else is refused.
- **Updates:**
  - The macOS app updates through Sparkle (EdDSA). Its appcast is generated by `release.yml` from the same signed release.
  - After an app update, if the bundled helpers are newer than the active generation, the app re-runs `self-install`.
  - Linux updates go through the package manager.
- **Skew policy:**
  - Apps require gateway protocol 4.
  - Optional methods are gated on `hello-ok.features`.
  - If the daemon's `server.version` is older than the app's minimum supported daemon, the app shows an "update daemon" state and does not attempt a degraded mode.
  - `installer-e2e` includes an app-newer-than-daemon skew case and a daemon-newer-than-app skew case.

### D6 — CLI interactive surface *(added, from the export)*
- Ship terminal chat, attach and resume plus an interactive slash-command registry in `metiq`.
- A separate full-screen TUI is not needed this round.

### D7 — Windows scope *(from the export)*

**Dec-D7 superseded (DD1, DD7):** a native C#/WinUI 3 Windows app is now in
scope. The original Windows decision below is historical.
- Windows gets the CLI, the daemon, an optional SCM service and the PowerShell installer.
- A native Windows GUI is out of scope.

---

## 4. Phases

### Phase 0 — Freeze the evidence, fix parity generation, remove raw diagnostic leakage, restore cross-platform builds · gate ☐

**Dependencies:** none.
- The diagnostic fix (0.4) and the Windows build fix (0.5) release independently.
- The frozen baseline blocks Phase 1+ compatibility *claims*, not local unit work.

**0.1 Freeze references.**
- Record reference URLs, full object IDs, commit dates and descriptor/spec blob hashes in a new `docs/parity/baseline.json`.
- Refresh upstream refs without rebasing local changes. For openclaw, finish `git fetch upstream`. For nips, preserve the local NIP-BRO-01 commit and read `upstream/master`.
- Hermes: record a canonical source URL, the archive SHA-256 and any available release or date. If provenance cannot be recovered, label it an unversioned comparison and exclude it from exact claims.
- FIPS: verify `v0.6.0` against the pinned commit, and use that version for compatibility tests even if a newer tag exists.

**0.2 Revision-pinned `paritygen`.** Change `cmd/paritygen/main.go` and add a new `cmd/paritygen/descriptor_source.go`.
- **Revision pinning:**
  - Add an optional `--openclaw-rev` flag, defaulting to `HEAD`.
  - Resolve it once, and read every descriptor and commit date from that object.
  - Keep the existing invocation, `--check`, `--gateway-only` and the output schema.
- **Layout selection:**
  - Select exactly one known CLI layout by paths **and** expected declaration names.
  - For the moved layout, inspect the pinned `command-catalog`, `-types` and `-policies` sources, and record the actual source blobs consulted.
  - *Delta @`6462ce248`:* `command-catalog-policies.ts` no longer exists and `command-catalog.ts` holds policy entries only. Read command names from `src/cli/program/{core-command-descriptors,subcli-command-metadata,command-group-descriptors}.ts`, and gateway rows from `src/gateway/methods/{core-descriptors,core-descriptors.appended}.ts`. Expect 72 CLI commands and about 589 gateway rows.
  - Test the resolved core/sub-CLI split against the upstream project's own projection.
  - Type and policy files contribute rows only if the pinned catalog actually defines rows there.
  - Fail on ambiguity, unsupported syntax, duplicate names, missing inputs, or a classification mismatch.
- **Row scanner.** Replace row regex matching with a bounded scanner for the supported static declarations:
  - skip comments and quoted strings correctly,
  - track bracket and brace depth,
  - split top-level rows,
  - extract only the top-level name (or first tuple slot) and the applicable `advertise` flag.
  - Reject dynamic spreads and expressions unless the frozen layout has a specific, tested static expansion.
- **No Node dependency** for Go generation. The upstream projection is an independent baseline verification only.
- **Write safety:**
  - Compute all files before writing, and stage the replacements.
  - Keep `--check` read-only.
  - Run the shell wrapper (`scripts/refresh-parity.sh`) from `ROOT_DIR` regardless of the caller's directory.

**0.3 Behavioural gap matrix.**
- Keep `methods.SupportedMethods()` as evidence of declaration only.
- Maintain a separate verified gap matrix in `baseline.json` (or a sibling doc). Each row records:
  - the reference behaviour,
  - the Metiq dispatch or CLI entry,
  - the scope,
  - side effects and persistence,
  - the test,
  - the disposition: `compatible`, `native-equivalent`, `accepted-deviation`, `planned` or `unverified`.
- Promote a row only on behavioural evidence.
- Retain authored gateway notes. Remove a classification only when its underlying descriptor vanishes, and preserve the rationale where it still applies.
- Also verify whether the December "missing" CLI candidates that `cmd/metiq/registry.go:101` registers (`audit`, `users`, `worktrees`, `attach`, `database`, `telemetry`, `connect`, `resume`) are real implementations or stubs.
- *Delta @`6462ce248`:*
  - Triage the roughly 213 new gateway rows (Appendix A, "Delta refresh") into dispositions.
  - Reclassify Metiq methods whose upstream counterparts were removed (`tasks.*`, `sessions.recover`, `sessions.compaction.*`, `doctor.memory.*` dreaming repair) as Metiq-only or native-equivalent.
  - Default dispositions for hosted/product families (`users.*`, `themes.*`, `openclaw.setup.*`, `openclawId.*`, `factory.*`, `push.web.*`, `portal.*`, `controlUi.*`, `projects.*`) are `accepted-deviation` with a one-line rationale each.
  - Operator-relevant families go to 2.1 as `planned` (see the 2.1 tranche list).

**0.4 Remove Anthropic's raw debug dump.**
- Delete the `/tmp/strand-api-debug.txt` write at `internal/agent/chat_anthropic.go:200-204`.
- Keep sanitized provider, status and error classification in existing logging. Payloads, response bodies and authorization headers do not belong in diagnostics by default.
- Document how operators should handle previously written dumps, without reading or deleting user files automatically.

**0.5 Cross-platform build restoration** *(added; the export placed the process split in Phase 8)*.
- Move `Setsid` process-group setup in `cmd/metiq/daemon_cmd.go:216` into new files `cmd/metiq/daemon_process_unix.go` and `cmd/metiq/daemon_process_windows.go`. The Windows file uses `CREATE_NEW_PROCESS_GROUP` / detached semantics.
- Extend the `ci.yml` build job with `CGO_ENABLED=0` builds:
  - `GOOS=windows` (amd64 and arm64) of `cmd/metiq` and `cmd/metiqd`;
  - `GOOS=darwin` (amd64 and arm64) of **both** `cmd/metiq` and `cmd/metiqd`. Today only the darwin/arm64 daemon is built.
- **Rationale:** `scripts/install.ps1` already advertises Windows binaries that cannot currently be built, and Phase 8 depends on all six targets compiling.

**Verify:**
- Tests:
  - `TestParseDescriptorArraySupportsTupleRows`
  - `TestParseDescriptorArrayStillSupportsObjectRows`
  - `TestMovedCLICatalog` (new)
  - `TestDescriptorScannerRejectsDynamicRows`
  - `TestDescriptorReadUsesPinnedRevision`
  - `TestGatewayOnlyPreservesCLI`
  - a raw-secret sentinel regression for Anthropic, asserting no file write and no body in logs.
- Commands:
  1. Run `go test ./cmd/paritygen ./internal/agent`.
  2. Refresh twice and confirm the second run is idempotent.
  3. Run `OPENCLAW_ROOT=… bash scripts/refresh-parity.sh --openclaw-rev <full-sha> --check`.
  4. Compare row counts and names with an independent upstream enumeration.
  5. Run the daemon and CLI parity suites.
  6. Run `GOOS=windows GOARCH=amd64 go build ./cmd/metiq ./cmd/metiqd`.
- CI: `parity-baseline` (new job) and the extended `ci.yml` build matrix.

---

### Phase 1 — Runtime/providers, usage, and two kinds of compaction · gate ☐

**Dependencies:** the Phase 0 baseline.
- Runtime and memory may land separately once the shared budget contract exists.
- Phase 2 consumes the turn output contract defined here.

**1.1 Reasoning policy.** Add a resolved turn reasoning policy in a new `internal/agent/reasoning_policy.go`.
- **Values:** `inherit`, `off`, or an explicit `minimal`, `low`, `medium`, `high`, `xhigh` or `max`, plus `adaptive` where the catalog marks a model as adaptive. An optional legacy numeric override applies only when no explicit level is set.
  - *Delta @`6462ce248`:* openclaw's `ALL_THINKING_LEVELS` (`src/auto-reply/thinking.shared.ts`) adds `xhigh`, `adaptive`, `ultra` and `persistent`.
  - `ultra` and `persistent` are openclaw-internal and are not sent to providers (`ProviderThinkLevel`), so Metiq treats them as `accepted-deviation`.
  - Per-model `thinkingLevelMap`, `supportedReasoningEfforts` and `reasoningEffortMap` live in `packages/model-catalog-core/src/model-catalog-types.ts`. That is the reference shape for Metiq's catalog fields.
- **Resolution order:** per-turn override → pinned session settings → agent config → provider default.
  - An explicit unsupported level fails before dispatch.
  - An inherited setting on an incapable model omits reasoning.
- **Where the mappings live:** model-specific capabilities and mappings go in the existing model catalog (`model_catalog.go`, `provider_registry.go`), not in provider-name guesses.
  - Fixed-budget Anthropic models use catalog bounds and reserve visible output.
  - Adaptive models use the supported effort level.
  - Responses sends the supported effort, replacing the hard-coded `effort:"medium"` at `chat_openai_responses.go:148`.
  - Chat Completions and Gemini send reasoning fields only for verified model/API families.
- **Consistency:** use the same resolution in buffered and streaming paths.
- **Plugin bridge:** pass capability-negotiated fields through `internal/plugins/providers/bridge.go:285`. Old plugins keep `ThinkingBudget`.

**1.2 Opaque provider continuation.** Carry signed Anthropic thinking and redacted blocks, and Responses reasoning items / `encrypted_content` where supported, as **opaque provider continuation**, not chat text.
- **Shape:**
  - Preserve the original content-block order.
  - Bind artifacts to provider, endpoint, model, credential profile and tool batch.
  - Keep them in turn-owned memory through tool rounds.
- **Never emit them** through the gateway, hooks, channel drafts, recall, compaction or telemetry. Do not persist private reasoning in this round.
- **Discard:** on a provider, model or profile change, or on restart, discard the continuation and reconstruct only valid visible transcript input.
- **Failure:** an unsupported replay, or an invalid continuation after tools have executed, fails the turn without rerunning those tools.
- **Responses route:**
  - Inspect `streamResponsesRequest` and the transport state first.
  - Preserve the existing SSE/WS fallback, and `previous_response_id` where valid.
  - Never use the ID on an incompatible route, or after a rejected continuation, without an explicit safe-retry decision.

**1.3 Turn output contract.** Extend the existing runtime output sink with ordered, user-visible `append` and `replace` semantics, rather than adding another stream loop.
- **Terminal ownership.** Provider lifecycle stays internal. The outer run owns status and exactly one terminal `final`, `aborted` or `error`.
- **Fallback:**
  - On a permitted fallback after text has been emitted, clear the previous attempt via `replace`.
  - Once a side-effecting tool may have run, do not replay the turn automatically.
- **Final text.** Final commitment-guarded text wins over draft output.
- **Cancellation** stops inference and tool waits through the turn context. It does not infer a completed tool action.

**1.4 Session pinning and auth profiles.**
- Add optional `provider_profile_id` and `model_override` strings to the session, absent by default. Persist them in a new `internal/store/state/session_runtime_metadata.go`.
- Reuse secret refs and `KeyRing` (`keyring.go`).
  - Key refresh, cache state and quota-failure state are profile scoped.
  - The session stores IDs only.

**1.5 Providers.**
- **Codex OAuth.** Add the official Codex/ChatGPT OAuth flow only after the Phase 0 baseline confirms a documented, permitted flow and token audience. Otherwise record a compatibility limitation, not a synthetic provider.
  - *Delta:* openclaw now has a native `openai-chatgpt-responses` API type, and bridges Codex auth through `extensions/acpx/src/codex-auth-bridge.ts`. Use these as the reference for the flow check.
- **Compatible routes first.** Add routes through the existing registries and plugin providers:
  - local llama.cpp, vLLM and SGLang first, then OpenAI-compatible hosted routes;
  - independent adapters only where auth, request or stream differences are verified.
- **Individually gated providers.** Gate LiteLLM, Hugging Face, NVIDIA, Venice, Cloudflare AI Gateway, Microsoft Foundry and Bedrock Mantle one by one, each on its endpoint contract and a live opt-in test.
  - DeepInfra already exists (correction).
  - *Delta:* add the `6462ce248` candidates listed in Appendix A (Alibaba, Baseten, BytePlus/Volcengine, Chutes, Featherless, Novita, Qianfan, StepFun, Tencent, Xiaomi, Kimi-coding, Requesty, …) to the same per-provider gate.
  - Mostly OpenAI-compatible routes first. Local `apple-fm`, `omlx` and `onnx` are evaluated with the local-runtime tranche.
- **No untested aliases** are advertised.

**1.6 Usage ledger.** Use the existing durable per-turn usage projection as the session ledger.
- **New fields on each terminal usage record** (all optional):
  - actual model and profile ID,
  - pricing revision,
  - currency,
  - cost in integer micros,
  - normalized input, output and cache counts.
- **Unknowns.** Unknown prices or counts stay absent, not zero.
- **Aggregation:**
  - Aggregate successful and failed provider attempts when authoritative usage exists.
  - Key them by the existing stable turn identity plus an attempt ordinal.
  - Write once with terminal telemetry, not on each cumulative usage delta.
- **Compatibility.** Existing `sessions.usage*` results stay backward compatible and additive.
- **Failure.** A persistence failure reports accounting as unavailable. Never retry a model call to repair accounting.

**1.7 Conversation compaction.** Resolve one `ContextBudget` in a new `internal/context/context_budget.go`.
- **Inputs:**
  - model window,
  - output reserve,
  - fixed prompt and tool estimate,
  - summary overhead (for summary requests),
  - estimator and safety margin.
- **Where it applies:**
  - Use it in preflight (`internal/agent/context_preflight.go`), in compaction admission (replacing the hard-coded `maxCtxTokens := 100_000` at `cmd/metiqd/main.go:4804`) and in the existing planner (`compaction_planner.go`, `session_memory_compact.go`).
  - Distinguish actual input pressure from a summary request's chunk budget.
- **Calibration:**
  - Use provider usage to calibrate only the same model and profile, against a comparable assembled-input estimate.
  - Keep calibration bounded and in memory.
  - On cold start, use the conservative fallback (`token_budget.go` `len/4` plus margin).
- **Reuse** sanitization, tool grouping and overflow classification.
- **Preserve** open tool exchanges and the recent tail.
- **Revision fencing.** Build off a transcript revision, and apply the summary, covered range and checkpoint only if the revision still matches.
- **One operation.** Explicit `/compact` and pressure-triggered compaction use the same operation.
- **When pressure compaction runs:**
  - It blocks only when the next model request would otherwise not fit.
  - Optional compaction can run off-turn and is discarded if stale.
- **Failure.** On overflow exhaustion, cancellation, conflict or persistence failure:
  - keep the original history;
  - reject an unfit new request with recovery guidance rather than silently clipping.

**1.8 Store maintenance.** Remove the ticker at `cmd/metiqd/memory_maintenance.go:28`, which violates the timer-as-handler guardrail.
- **Policy.** Keep `ShouldCompactMemory` (`internal/memory/compaction_triggers.go`) as policy evaluation.
- **Wakeups.** Add a coalescing post-commit wakeup from each concrete memory store (new `internal/memory/maintenance_wakeup.go`), plus startup, config-change and resume wakeups.
- **Worker:**
  - One daemon-owned worker reads durable counters.
  - It checks `acceptWork` before claiming maintenance.
  - It serializes with the store's maintenance gate.
- **Daily maintenance:**
  - A one-shot scheduled daily maintenance job is calendar work, not a periodic check for writes.
  - Schedule it only while the store is dirty.
  - Treat missed due work as eligible on startup and on resume.
- **Load skip or transient failure:**
  - Retain the dirty state.
  - Re-arm one bounded retry using `CheckInterval`, and never spin.
- **Counters:**
  - Successful maintenance clears only the write watermark that its transaction covered.
  - No-op or failed writes do not increment the counter.
  - Wire every concrete `Store` implementation that owns durable write counters, including active JSON-vector compatibility paths.
- **Legacy stores** that cannot supply mutation state keep startup and manual operations only, with no fake write-trigger support.
- **Dreaming** stays separately gated and off by default.

**1.10 Memory feature delta review** *(added from the `6462ce248` refresh)*. Classify each of the following against Metiq, with a disposition, and implement only those marked `planned`.
- **Active memory** (`extensions/active-memory`): pre-reply recall through a recall sub-agent, with escalation and `/active-memory on|off|status`. Compare it with Metiq's `internal/memory/active_recall.go` first.
- **Forget pipeline** (`extensions/memory-core/src/memory-forget-*.ts`): user-initiated forgetting across index sources. This is likely `planned`, because it is a privacy requirement.
- **Session tombstones and backfill/ingestion** (`memory-session-tombstones.ts`, `session-backfill*.ts`, `session-ingestion.ts`).
- **Standing intents and short-term promotion** (`standing-intents*.ts`, `short-term-promotion-*.ts`). Compare these with Metiq's `promotion.go` and `grounded_short_term.go`.
- **Context-engine compaction watchdog and compacted-turn replay** (`src/context-engine/compaction-watchdog.ts`, `src/agents/compaction-{replay,recovery-lifecycle-error}.ts`). These inform 1.7 failure handling.

**1.9 Session search and project memory.**
- **Session search tool.** Add a read-only `session_search` tool in a new `internal/agent/toolbuiltin/session_search.go`.
  - *Delta:* incognito or ephemeral sessions are excluded from results, matching openclaw `src/agents/tools/sessions-search-tool.ts` (`isIncognitoSessionKey`).
  - Snippets are bounded and ranked, and audience restrictions apply (`session-transcript-search-policy.ts`).
  - It runs over the existing indexed session search.
  - It applies the same principal and workspace/session visibility filters **before** returning snippets.
  - Results are bounded, with no cross-tenant fallback.
  - Reference: hermes `tools/session_search_tool.py`.
- **Project memory.** Extend project bootstrap loading in `internal/agent/bootstrap_files.go:35`.
  - Walk from the trusted workspace root to the working directory, outer to inner, honouring existing root precedence.
  - Support `CLAUDE.md` and explicit local `@include`s within that trusted root only.
  - Enforce canonical path containment, cycle, depth and total-byte bounds, and deterministic order. No network includes.
  - Preserve provenance, and keep workspace instructions below managed policy.

**Verify:**
- Tests:
  - `TestReasoningResolutionByModel`
  - `TestToolRoundOpaqueReplay`
  - `TestFallbackDoesNotReplayExecutedTool`
  - `TestUsageLedgerDeduplicatesTerminalWrite`
  - `TestCompactionUsesAdmissionBudget`
  - `TestCompactionRevisionConflictKeepsHistory`
  - `TestMemoryWakeupDuringCompaction`
  - `TestMemoryResumeSchedulesMissedDaily`
  - `TestSessionSearchFiltersBeforeSnippets`
  - `TestBootstrapIncludeContainment`
- Command: `go test -race ./internal/agent/... ./internal/context ./internal/memory/... ./cmd/metiqd`.
- Exercise the buffered, SSE and WS routes with recorded fixtures, plus opt-in provider smoke tests.
- CI: `runtime-replay`, `memory-lifecycle`.

---

### Phase 2 — Gateway/CLI compatibility, Web UI, channel delivery · gate ☐

**Dependencies:**
- Phase 0 for method selection.
- The Phase 1 stream contract (1.3) for channel previews.
- Gateway v4 client work can begin against the unchanged existing contracts.

**2.1 Gateway methods.** Every refreshed gap follows the same pipeline: descriptor → schema → centralized scope and startup admission → production handler → state owner → event/response projection.
- Reuse `sessioncoord`, checkpoint storage, ownership checks and existing subscriptions.
- **Per-method requirements:**
  - **`sessions.patchMany`.** Validate all items, revisions and authorizations before one atomic store mutation. Emit one post-commit change notification per affected session. No partial write on validation failure.
  - **`sessions.move`:**
    - Preserve canonical session identity, and use an ownership/revision fence.
    - If the upstream contract really requires rekeying, add an explicit compatibility adapter only after proving atomic lineage and subscription preservation.
    - Otherwise record a divergence.
  - **`session.members.listEvidence`.** Project only authorized membership evidence, with unknown provenance made explicit.
  - **`device.scopes.requestUpgrade` / `waitUpgrade`.** Reuse the pairing approval and notification state. `wait` is cancellable and never authorizes unapproved scopes.
  - **`sessions.catalog.startTerminal`.** Reuse the PTY owner, workspace and execution policy. No independent shell dispatcher.
  - **`plugins.inspect`.** Wire it to read-only registry/trust inspection, but only after matching upstream behaviour and persistence.
  - **`update.hold`.** Moved to 8.4 *(critique #6)*. Today `metiq update` only prints a curl hint (`admin_ops_cmd.go:40-65`), so there is no updater policy to wire until the verified updater lands.
  - **`sessions.companion.*`.** Implement only operations backed by real attachment, node or session ownership, and record unsupported semantics explicitly.
- **Delta tranche @`6462ce248`.** These are operator-relevant families that are `planned` by default, subject to 0.3. Each follows the same descriptor → handler pipeline.
  - **Chat steering and inputs:** `chat.{inject,steerNow,pendingInputs.own,pendingInputs.dismiss}` and `sessions.{steerActive,steerTarget}`. These reuse the existing mailbox and steering rules, the same owner used by 3.2.
  - **`chat.history` delta mode:** `deltaCursor`, `knownState`, `pendingInputs`, `inFlightRun` and `activity`. Native clients use it for reconnect reconciliation in 6.1, so it lands before 6.1 is consumed by apps.
  - **Session files and reactions:** `sessions.files.{stat,download,preview,preview.release,assets}` (workspace-scoped and read-only) and `session.reactions.{list,set}`.
  - **Cron:** `cron.{history,acknowledgeFailure}`.
  - **Auth status:** `models.{authLogin,authRefresh,authSetApiKey,authOrderSet,authProfileRename}` (bound to 1.4 auth profiles) and `mcp.{authLogin,authLogout,authStatus}` (bound to 4.6).
  - **Memory:** `memory.{get,status}`.
  - **Diagnostics:** `diagnostics.capabilities`. The profiling methods are admin-only and deferred.
  - **Transcripts:** `transcripts.{list,get,export,status}`.
  - **Skills library:** `skills.library.*` (bound to 4.5 provenance).
  - **Pairing:** `device.pair.code` (D8 setup code).
  - **Native exec approvals:** `exec.approvals.native.commit`, which native apps use for approval commits in 7.3. Verify its semantics first.
  - **Moved to 8.4:** `update.runs.*` and `backup.*` belong with the updater.
- **Divergences to preserve** unless the frozen review finds a real equivalent:
  - `diagnostics.lanes`,
  - hosted `projects.*` and `tools.github.*` / `sessions.github.publish`,
  - `desktop.*` / `worker.desktop.*`,
  - branded Control UI (`portal.*`, `progressCard.*`, `push.web.preferences.*`, `controlUi.*`).
  - The Metiq native desktop app is not an openclaw desktop-worker host.
- **Files:**
  - `internal/gateway/methods/{method_registry,schema_methods,schema_nodes}.go`
  - `internal/gateway/ws/runtime.go`
  - `cmd/metiqd/control_rpc_nodes.go`
  - new `cmd/metiqd/control_rpc_parity.go`, which wires dispatch only. Session, terminal, plugin and update mutations stay in their owning packages, not in parallel stores.

**2.2 CLI.**
- **Commands:**
  - Expose only commands that have working handlers. An alias points to the same dispatch and policy, never to a stub.
  - Use the existing session, attach and resume contracts, and the streaming client (Phase 6.1 when available), for interactive use.
- **Slash commands:**
  - Add `/resume`, `/fork`, `/compact`, `/model`, `/permissions`, `/status`, `/usage`, `/diff` and `/review` via one interactive command registry in a new `cmd/metiq/interactive_cmd.go`.
  - Each has a non-interactive equivalent or an explicit unsupported result.
  - Diff and review execute only in the selected, authorized workspace.
  - Permission views never grant privileges implicitly.
- **Scope:** ship terminal chat, attach and resume on the CLI. A separate full-screen TUI is not needed (D6).
- **Verify first:** check every December missing-command candidate in `cmd/metiq/registry.go` before adding names.
- *Delta @`6462ce248`* — additional upstream commands:
  - **`planned`:** `chat`, `devices`, `pairing`, `terminal`, `tools`, `uninstall` (delegating to 8.4) and `dashboard` (opening the web UI).
  - **Disposition required in 0.3:** `templates`, `storage`, `docs`, `id`, `pair`, `worker`, `reset`, `promos`, `clawbot`, `crestodian`.
  - **`tui`:** `accepted-deviation` per D6.

**2.3 Web UI.**
- **New views:** add routed activity/log/debug, providers/secrets, plugins, worktrees and canvas views (`internal/webui/src/js/views.js`, new `operator-views.js`, `gateway-client.js`).
  - They use authorized live methods.
  - Leaving a route cancels its requests and unsubscribes.
- **Secrets:** render secret refs and status only, never resolved secret values.
- **Canvas:** sandbox canvas content on a separate origin, or in the existing isolated frame host.
- **States:** unsupported or denied features have explicit empty, disconnected and permission states.
- *Delta views:* `approvals`, `question`, `devices`, `search`, `skill-workshop` (with 4.5), `memory-import`, `model-setup`/`connection` (onboarding) and `access`. Check Metiq's existing `usage`, `terminal`, `skills` and `boards` views against openclaw's `usage`, `terminal`, `skills` and `workboard` pages for feature depth.
- **Docs:** document runtime `replace` and reconnect semantics in `docs/parity/protocol-v4-chat-streaming.md` without bumping v4.

**2.6 Protocol v4 alignment** *(added from the `6462ce248` refresh)*.
- **Chat event fields.** Emit and document the additive v4 chat fields that openclaw now defines (`packages/gateway-protocol/src/schema/logs-chat.ts`):
  - `final.yielded`;
  - `aborted.localModelMayStillBeFinishing` and `aborted.errorMessage`;
  - `error.errorKind` ∈ {`refusal`, `timeout`, `rate_limit`, `context_length`, `state_contention`, `unknown`}, mapped from Metiq's failover classification in 1.3;
  - `status.phase` retry info (`attempt`, `maxAttempts`, `reason`, `retryAt`).
- **`chat.history` delta mode:** implement `deltaCursor` and `knownState` (tranche above).
- **Connect params.** Accept `ConnectParams.auth.bootstrapToken` (D8) and tolerate the `approvalRuntimeToken` and `agentRuntimeIdentityToken` fields: ignore them with a diagnostic unless implemented, and never fail strict decoding on them.
- **Version negotiation.** Keep Metiq's negotiable range at 1–4 for existing CLIs, but native apps and `pkg/metiqclient` pin `[4,4]`, as upstream's `MIN_CLIENT_PROTOCOL_VERSION=4` does.
- **Verify:**
  - `TestChatErrorKindMapping`
  - `TestChatHistoryDeltaCursor`
  - `TestConnectToleratesUnknownAuthTokens`
  - Update `docs/parity/protocol-v4-chat-streaming.md` with fixtures.

**2.7 First-run pairing server path (D8)** *(added 2026-12-18)*. This is server work, independent of client architecture.
- **Current state:**
  - `hello-ok` never sets `HelloAuth.DeviceToken` (`internal/gateway/ws/runtime.go:651-682`).
  - `ConnectAuth` has no `bootstrapToken` (`internal/gateway/protocol/frames.go:36-41`), and strict connect decoding rejects unknown fields.
  - `device.token.rotate` does issue tokens (`cmd/metiqd/main_pairing.go:670-715`), but it is not the first-run path.
- **Changes:**
  - Deliver the device token in `hello-ok` when a pairing completes.
  - Implement `device.pair.code`: single-use, 10-minute expiry, scope-bound, issued only by an authorized operator.
  - Add strict `auth.bootstrapToken` redemption, which pairs exactly one device and never grants more than the issuer chose.
- **Verify:** `TestHelloOKDeliversDeviceToken`, `TestBootstrapTokenSingleUse`, `TestBootstrapTokenExpired`, `TestBootstrapTokenScopeBound`.

**2.8 Empty `replace:true` delivery** *(added 2026-12-18)*. A clearing replacement must reach clients, which 1.3's "fallback clears via `replace`" requires.
- **Current state:**
  - `ChatStream.DeltaWithMetadata` drops empty text even with `replace:true` (`internal/gateway/ws/event_bus.go:499-514`).
  - `flushCoalescedChatChunkLocked` drops an empty `DeltaText` regardless of `replace` (`internal/gateway/ws/runtime.go:469-484`). Coalescing is off in stock `metiqd`, but the path must still be correct.
- **Verify:** regression tests for an empty append (still suppressed), an empty replace (delivered), and replace-then-terminal, both with and without coalescing.

**2.4 Channel reply streaming.** Wire the existing reply-delivery owner (in a new `cmd/metiqd/channel_reply_stream.go`) to create one `DraftStreamController` (`internal/gateway/channels/draft_stream.go`) per eligible reply, with the exact channel/account/thread destination.
- **Eligibility:**
  - Require advertised edit support **and** an effective sender with a platform receipt for that destination.
  - Wrappers, including encryption wrappers, must preserve the policy rather than expose cleartext edits.
  - Disable the preview when reply/thread placement or final delivery shape cannot be preserved.
- **Concurrency:**
  - A per-reply worker serializes network operations and holds only the latest desired preview.
  - Provider callbacks never wait for channel I/O.
- **Final text:**
  - Keep preview truncation separate from the authoritative final text.
  - When the final fits, edit the same message.
  - Otherwise, retract the preview if supported and use the existing full delivery, splitting and attachment policy. If retraction is not supported, keep a clearly marked incomplete preview and deliver the authoritative final through the existing path.
- **Indeterminate send.** If an initial send may have succeeded without a usable receipt, do not resend blindly. Surface indeterminate delivery.
- **Abort or error.** Remove the preview where supported, or mark it interrupted. Never send a successful final.
- **Finalize once,** after in-flight operations settle, using bounded shutdown and cancel contexts.
- **SDK surface.** Keep the current SDK base interfaces (`internal/plugins/sdk/api.go`). Add optional contracts only where a real adapter uses them.

**2.5 Channel adapter conformance.** Adapter changes live under `internal/extensions/<adapter>/`, next to the handle implementation and its conformance test.
- **Feature work:**
  - **Typing:** add it where it is missing (email, iMessage/BlueBubbles, Google Chat, Mattermost, Feishu, IRC, SMS, Twitch) and the platform supports it.
  - **Media:** add or fill it in for MS Teams (`attachments.go` is 37 lines), Google Chat, email and WhatsApp Web, using the existing direct text/media contracts.
  - **Telegram:** native commands via `setMyCommands`.
  - **Signal:** reply semantics, independent of threads.
  - **Discord:** audio (the `SendAudio` stub) only where real delivery is verified.
  - Do not advertise a no-op capability.
- **Upstream-only adapters.** Review openclaw `voice-call`, `zoom-meetings`, `teams-meetings`, `slack-huddles`, `facetime`, `x`, `tlon` and hermes `ntfy`, `simplex`, `a2a`, `webhook`, `api_server` one by one.
  - Implement an adapter through the existing extension path only with a verified vendor API, credential model, and inbound/outbound test.
  - Otherwise record a reasoned defer or a native alternative.
  - Do not clone hosted product infrastructure for count parity.
  - *Delta @`6462ce248`:* also review:
    - openclaw `a2a` (A2A v1.0 as a channel, the second upstream after hermes);
    - `reef` (E2E claw-to-claw messaging; compare it with Metiq's Nostr ACP, likely `native-equivalent`);
    - `google-meet` (a sibling of the meeting adapters);
    - `imap` trigger (covered by Metiq email; verify);
    - `session-share`;
    - `mcp-events` and `mcp-relay`.
  - openclaw `extensions/nostr` (a NIP-04 DM channel) is `native-equivalent`, because Metiq is Nostr-native and NIP-17-first.
- **Capability vocabulary** *(delta)*:
  - Align optional SDK capability flags with openclaw's `ChannelCapabilities` (`types.core.ts:180`): `reactionSlots` (single/multiple), `unsend`, `effects`, `groupManagement`, `polls`, `mediaMaxMb.inbound`, `tts.voice`, `blockStreaming`.
  - Add each only where a real adapter implements it.
  - Use upstream's `streaming.blockStreamingCoalesceDefaults` (`minChars`, `idleMs`) as the reference default for 2.4's preview cadence.
  - openclaw's `ChannelPlugin` (`types.plugin.ts:65`) now also has `pairing`, `groups`, `mentions`, `identityLink`, `elevated`, `lifecycle`, `bindings`, `conversationBindings`, `agentPrompt`, `gatewayMethods`, `reload` and `configSchema` adapters. Classify these in 0.3; do not port them wholesale.

**Verify:**
- Tests:
  - `TestAdvertisedMethodsDispatchWithScopes`
  - `TestPatchManyAtomicOnConflict`
  - `TestNodeScopeUpgradeWaitCancels`
  - CLI golden help/flags tests and live-handler tests
  - Web UI session-switch, reconnect and permission fixtures
  - `TestDraftFinalizeDuringEdit`
  - `TestDraftMissingReceiptIsIndeterminate`
  - `TestDraftThreadRouting`
  - `TestDraftDoesNotTruncateFinal`
  - adapter reply, media and auth fixtures
- Commands:
  - `go test -race ./internal/gateway/... ./cmd/metiq ./cmd/metiqd`
  - adapter conformance
  - Web UI build and tests through `scripts/build-webui`
- CI: `gateway-contract`, `channel-conformance`, `webui`.
- Manual:
  - an approval,
  - a threaded long reply with a real adapter, confirming the preview edit and the authoritative final.

---

### Phase 3 — Local subagents and editor ACP · gate ☐

**Dependencies:**
- Phase 1 run semantics, and Phase 4 containment, before enabling external backends.
- Local wiring (3.1–3.2) can land independently.

**3.1 Unify local subagent lifecycle.**
- **Owners:**
  - Keep the durable daemon `SubagentRegistry` as the authority for lineage, admission and outcomes.
  - Keep `agentRunController.launchManagedRun` as the daemon shutdown owner.
- **Typed orchestrator:**
  - Adapt `internal/agent/subagent.Orchestrator` (`orchestrator.go:240`, currently dead code) to use those owners.
  - Remove or restrict duplicate admission state rather than creating a second live registry.
- **One admission path:**
  - Route `sessions.spawn` and `session_spawn` (`cmd/metiqd/main.go:3575`, `agent_run_orchestrator.go:162`) through one admission transaction.
  - That transaction reserves the depth and live budget, and persists parent, child and run correlation before the worker launches.
  - A launch refusal writes a terminal outcome.
- **Crash recovery:**
  - Reuse the existing completion-delivery reconciliation across a crash.
  - Do not restart an in-progress run automatically.
- **Orphaned classification.** Resolve the `agent_spawn` classification (`permissions/classification.go:417`) by binding it to the unified spawn tool or removing it.

**3.2 Parent controls and file-defined agents.**
- **Operations.** Add authorized list, steer, send-input, cancel and resume operations, scoped to parent ownership and run generation (reference: codex `multi_agents`).
  - *Delta reference:* openclaw now models this as tools: `agents_list`, `agents_wait` (collect by runId), `sessions_yield`, `sessions_send` (follow-up, resume and steer) and `subagents` (list and cancel).
  - `sessions_spawn` adds:
    - `context: isolated|fork`;
    - `sandbox: inherit|require`;
    - `mode: run|session`, with thread binding;
    - `completionTarget` and `expectsCompletionMessage`;
    - swarm options `outputSchema`, `groupId` and `collect`.
  - Adopt `context`, `sandbox: require` and `outputSchema` in v1, since they map to existing creator-sandbox and result semantics. Treat swarm grouping as `planned` after 3.2.
  - In-session input uses the existing mailbox/steering rules. Unsupported steering is explicit.
  - Resume creates a new run linked to the old one, and never reopens a terminal run.
- **File-defined agents.** `agents/*.md` files are trusted workspace inputs.
  - Their metadata is validated and their paths bounded.
  - They may narrow tools and budgets.
  - They cannot widen the creator's sandbox, memory scope or permissions.

**3.3 Editor-facing Agent Client Protocol (Zed ACP) server.**
- **Where:** add a new `internal/editoracp` package (`server.go`, `protocol.go`), with `metiq acp serve` (new `cmd/metiq/acp_cmd.go`) as the stdio endpoint.
  - References: openclaw `src/acp/{server,translator}.ts`, hermes `acp_adapter/server.py:675-875`.
- **Protocol:** framed, newline-delimited JSON-RPC per the pinned schema.
  - Supported: initialize/capabilities, new session (and load where supported), prompt, cancel, session update, and permission round trips.
  - *Delta @`6462ce248`:* openclaw's server (`src/acp/translator*.ts`, now split into modules) also implements `session/list`, `session/resume`, `session/close`, `authenticate`, `setSessionMode` and `setSessionConfigOption`, with a session-create rate limit and an absolute-cwd assertion. Implement `list`, `resume` and `close` (mapping to 3.2 resume semantics), the rate limit and the cwd assertion in v1. Implement mode and config options only where they map to existing Metiq session settings (model and reasoning from 1.1/1.4).
  - Advertise no unsupported capability.
- **I/O discipline:**
  - Stdout carries protocol only; stderr carries redacted diagnostics.
  - One writer serializes messages.
  - Per-session prompt execution is single-flight.
  - Context cancellation applies on prompt cancel and on EOF.
  - Exactly one response per request.
- **Authorization:**
  - Bind the local process to the configured gateway operator principal.
  - Editor file and terminal capabilities are granted only when negotiated, and route through effective policy.
  - No direct bypass of daemon execution permissions.

**3.4 Outbound ACP backends.**
- **Adapter.** Implement a supervised stdio adapter for `acp.BackendRuntime` (`internal/acp/backend.go:143`) in a new `internal/acp/editorbackend/backend.go`.
- **Registration:**
  - Register only configured, pinned executable adapters for Codex and Claude that pass protocol conformance.
  - A vendor without a supported ACP endpoint needs its own documented adapter, or stays unavailable.
  - *Delta reference:* openclaw's outbound harness is `extensions/acpx`, which has a Codex adapter, an agy adapter, a harness catalog and rewind/reset. Use it as the conformance reference for Codex.
- **Mapping:**
  - Session IDs map into `RuntimeHandle`, and updates into typed `RuntimeEvent`.
  - Permission requests go to the existing approval owner, with deny on timeout or disconnect.
- **Turn contract.** `RunTurn` keeps its exactly-one-terminal-then-close contract, including on cancellation or pipe failure. Reserve terminal delivery independently of data buffering.
- **Close.** `Close` cancels work, closes pipes and reaps children.
  - Preserve persistent backend IDs only where supported.
  - Never persist process handles.
- **Unchanged:** Nostr ACP message versions, sender checks, pipeline semantics and FIPS routing.

**Verify:**
- Tests:
  - `TestSpawnUsesDurableAdmission`
  - `TestRestartReconcilesChildWithoutReplay`
  - `TestSteeringChecksOwnerAndGeneration`
  - `TestEditorACPCancelDuringPermission`
  - `TestBackendTerminalOnProcessExit`
- Command: `go test -race ./internal/acp/... ./internal/editoracp/... ./internal/agent/subagent/... ./cmd/metiqd`.
- CI: `acp-interop`, which uses a pinned stdio fixture plus the existing Nostr ACP regression suite.
- Manual:
  1. Connect from Zed.
  2. Complete one prompt and deny another.
  3. Cancel a live turn.
  4. Close the editor and confirm no orphan processes remain.

---

### Phase 4 — Security, secrets, plugins, skills, hooks, MCP · gate ☐

**Dependencies:** Phase 0. The containment and vault gates block privileged native/node features (Phase 7) and outbound ACP (3.4).

**4.1 Native sandbox drivers.** Extend the existing registry (`internal/sandbox/backend_registry.go`) with `seatbelt` on macOS and `bwrap` on Linux, in new files `seatbelt_darwin.go` and `bwrap_linux.go`.
- Both drivers are opt-in and fail-closed. References: codex `codex-rs/sandboxing/src/{seatbelt.rs,bwrap.rs}`, `seatbelt_base_policy.sbpl`, `seatbelt_network_policy.sbpl`, `codex-rs/linux-sandbox`.
- **What the drivers must enforce:**
  - Bind only policy-approved workspace and read-only mounts.
  - Isolate scratch and home.
  - Scrub inherited env and handles.
  - Disable network by default.
  - Refuse profiles whose requested constraints the driver cannot enforce.
- **Linux specifics:** use namespaces and a tested default syscall policy. Landlock is additive only if probed and tested, and is never a fallback to broader access.
- **Unsupported hosts:** use the existing enforcing backend where configured. Otherwise deny sandbox-required runs.
- **Preserved:** the creator-role requirement and canonical approval revalidation.
- **Config conformance vs runtime availability:**
  - `CheckPolicyConformance` stays read-only. Fix its remediation text at `internal/policy/conformance.go:121`, which currently names `seatbelt`, `nsjail` and `firecracker`, none of them registered, so that it only names drivers that exist.
  - The doctor runs backend probes.
- Do not silently change Docker defaults.
- *Delta @`6462ce248`:* openclaw now ships `podman`, `openshell` and `crabbox` sandbox backends (`extensions/*`). These are `deferred` candidates for the registry after the two native drivers. Podman is the only one with clear Linux operator value, as a rootless alternative to Docker.

**4.2 Vault adapters** (daemon/CLI side), behind the existing secret-store contract in `internal/secrets/keychain_{darwin,linux}.go`. Custody split per D9.
- **Linux:** replace the `secret-tool` shell-out with a pure-Go Secret Service D-Bus client, keeping `CGO_ENABLED=0`.
- **Darwin:** keep the `security` helper, since the daemon is cross-compiled with `CGO_ENABLED=0` (`ci.yml:85`). Pass secret material via stdin, never argv, and handle its exit codes as typed errors (`locked`, `not-found`, `denied`). New writes are limited to about 2 KiB by the `security` helper's input size; oversized writes fail explicitly, without a plaintext fallback.
- **Native apps** use Keychain (Swift) and libsecret (C) directly for their own secrets (D9).
- **Build constraints:** use them so headless daemon/CLI builds do not acquire mandatory desktop dependencies.
- **Compatibility:** keep `SecretRef` serialization, and preserve existing service/account lookup names where possible.
- **Failure handling:**
  - Keyring locked: prompt, cancel or deny, or surface `locked`.
  - Backend missing: allow explicit existing headless env/file/store refs where valid.
  - Never silently store native identity secrets in plaintext.
- *Delta:* openclaw now ships HashiCorp Vault and 1Password secret providers. Classify them as `deferred` `SecretRef` backends; they are not v1 scope.

**4.3 Untrusted content.**
- Managed, Nostr and remote content stays labelled untrusted. It cannot issue tool grants or managed instructions.
- Add provenance tests for channel and NIP-44 ingress (confirming the `audit.go:436` E2E path) and for external pages and documents. Reference: openclaw `src/security/external-content.ts`.
  - At `6462ce248` this file wraps content in randomized-boundary markers, sanitizes spoofed markers (including Unicode homoglyph and angle-bracket folding) and carries a source enum. Port the boundary-randomization and spoof-folding tests as fixtures.
- Fix only verified trust-boundary gaps.

**4.4 Hooks.** Extend the Claude hook mapping in `internal/plugins/hooks/claude.go:37` (5 events today) only alongside real lifecycle emitters. Declare the new events in a new or extended `internal/plugins/registry/hook_events.go`.
- **Events to map** to typed `registry.HookEvent`s, each with documented cancellation and decision semantics:
  - SessionEnd
  - SubagentStart and SubagentStop
  - PreCompact and PostCompact
  - PermissionRequest and PermissionDenied
  - Notification
  - PostToolUseFailure
  - StopFailure
  - InstructionsLoaded, ConfigChange, CwdChanged and FileChanged
  - WorktreeCreate and WorktreeRemove
  - TaskCreated and TaskCompleted
  - Elicitation and ElicitationResult
- **Semantics:**
  - Observers run after committed state and cannot roll it back.
  - Only existing pre-action policy hooks can block, and they never override a deny.
- **Execution:** use sanitized payloads and the existing sandbox execution, with no host environment passthrough.
- **Unknown names:** an unsupported hook name produces a diagnostic, not a successful no-op.
- **Native hook reconciliation** *(delta @`6462ce248`)*. openclaw's `PLUGIN_HOOK_METADATA` (`src/plugins/hook-types.ts`) defines 39 native hooks, against Metiq's 35 (`registry/hooks.go`).
  - Classify these in 0.3: `before_model_resolve`, `agent_turn_prepare`, `before_prompt_build`, `before_agent_reply`, `before_agent_finalize`, `before_channel_ingress`, `inbound_claim`, `message_sending`, `reply_payload_sending`, `tool_result_persist`, `before_message_write`, `run_stopped`, `subagent_progress`, `subagent_delivery_target`, `heartbeat_prompt_contribution`, `cron_reconciled`, `cron_changed`, `skill_changed`, `before_dispatch`, `reply_dispatch`, `before_install`, `resolve_exec_env`.
  - Add the ones with existing Metiq emitters. `before_install` (the install-policy command) pairs with 4.5. `resolve_exec_env` pairs with 4.1's env scrubbing.
  - Plugin permission requests (`plugin.approval.*`) already exist in Metiq's web UI subscriptions. Verify parity.

**4.5 Skills and registry provenance.**
- **Manifest fields.** Extend `skills.Manifest` (`internal/skills/skills.go`) with optional YAML `allowed-tools` and `paths` string lists.
  - Absent means current behaviour.
  - An explicit empty tool list authorizes no extra skill-scoped tools.
  - `paths` restricts activation to canonical workspace-relative matches; it does not grant filesystem access.
  - Effective tools are the intersection with managed and session permissions.
- **Install records.** Add an immutable registry origin, revision/digest, trust decision and scan result.
- **Ingestion:**
  - Reuse the ClawHub plumbing (`internal/plugins/installer/clawhub.go`).
  - Add pinned local, Git and marketplace ingestion through the same validation and staging path.
  - Reference formats: claude-code `.claude-plugin/marketplace.json`; hermes `plugins_provenance.py` and its four hub sources.
- **Delta @`6462ce248` — skills and plugins:**
  - **Correction on sources.** openclaw's skill frontmatter (`docs/tools/skills.md`) has **no** `allowed-tools` or `paths`. Those come from the claude-code skill format, which stays the reference for them.
  - **openclaw command-dispatch fields to support:** `command-dispatch: tool`, `command-tool`, `command-arg-mode`, plus gating via `metadata.openclaw.{requires,install[],os,always,primaryEnv}`. These are needed to load ClawHub skills faithfully.
  - **Install-policy hook:** openclaw's external `before_install` command (`src/security/install-policy.ts`) is the reference for 4.5's failed-verification behaviour.
  - **Plugin manifest fields:** classify the new fields (`docs/plugins/manifest/*`: `trustedToolPolicies`, `agentToolResultMiddleware`, `subagentProfiles`, `externalAuthProviders`, `documentExtractors`, `webContentExtractors`, activation triggers, UI surfaces) in 0.3. Accept only those whose contract Metiq's Goja/Node runtimes can host.
- **Lockfile.** A new `internal/skills/lockfile.go` records source and digest, never credentials.
- **Compatibility and failure:**
  - Old manifests and load records stay readable, with unknown provenance and no trust elevation.
  - A failed verification leaves active installs unchanged.

**4.6 MCP** (`internal/mcp/manager_connection.go`).
- **Transports:**
  - Preserve the existing `http`, the legacy `sse` alias, and inferred URL behaviour for old configs.
  - Add an explicit `sse-legacy` for real legacy HTTP+SSE, and keep `stdio`.
  - Do not try multiple transports after authenticated requests.
- **Credentials:**
  - Reuse header injection, but scope credentials to the configured origin.
  - Disallow cross-origin credential forwarding.
- **Elicitation and sampling:**
  - Add negotiated callbacks, bound to principal, workspace and budget.
  - Route approval and prompting through existing surfaces.
  - Deny unsupported or unattended requests, and close waiters on disconnect.
- **Server mode.** Add `metiq mcp serve --stdio`, in a new `internal/mcp/server.go` and `cmd/metiq/mcp_cmd.go`.
  - It exposes a minimal, allowlisted set of read-only workspace tools and resources under existing policy.
  - It does not expose arbitrary daemon RPC or exec.
  - Stdout is reserved for protocol.
  - Sessions and child processes close on shutdown.
  - *Delta:* openclaw's `mcp serve` exposes **channel conversations** over stdio (`src/mcp/channel-server.ts`), plus plugin and openclaw tool servers. Metiq v1 keeps the read-only workspace scope. A conversation-exposing mode is `planned` only behind operator scopes, after 4.3 provenance lands.
- **Elicitation detail** *(delta)*. openclaw implements form **and URL** elicitation (`src/agents/mcp-client-elicitation.runtime.ts`) and no sampling. URL elicitation opens only through an explicit user action in a native or web client, never automatically.

**Verify:**
- Tests:
  - `TestSandboxDriverFailsClosed`
  - real filesystem, egress and argv-approval tests on Linux and macOS
  - `TestLockedVaultDoesNotFallBack`
  - `TestHookObservesOnlyCommittedTransition`
  - `TestSkillCannotWidenPermissions`
  - `TestMCPCredentialsStayOnOrigin`
  - `TestMCPElicitationCancel`
- Command: `go test -race ./internal/{sandbox,policy,secrets,plugins,skills,mcp}/... ./cmd/metiq ./cmd/metiqd`.
- CI: `sandbox-enforcement`, `extension-contracts`, `mcp-interop`.
- Manual: with a locked keyring, and with a missing sandbox binary or permission, verify actionable errors and that nothing executes.

---

### Phase 5 — NIPs and FIPS v0.6.0 · gate ☐

**Dependencies:** Phase 0. Independent of the UI. Blocks the FIPS remote gateway (6.3) and the relay-chat release (6.4).

**5.1 Changed-NIP matrix.** Review the changed NIPs against the pinned `upstream/master` blobs. For each one:
- capture the normative change,
- identify the actual ingest and emit paths,
- add a wire fixture.

Coverage per NIP:

| NIP | Upstream change | What to cover in Metiq |
|---|---|---|
| NIP-01 | CLOSED/OK parameter (`98b57cf`); empty-filter and limit-0 clarifications (`0b5532c`, `37db639`, `c3fd9af`) | OK and CLOSED reason handling; empty filters and `limit: 0` |
| NIP-22 | Kind 1111 replies to kind 1 (`13664fb`) | Kind-1111 reply references |
| NIP-42 | Auth timing (`7b2b463`) | Challenge-bound AUTH timing |
| NIP-51 | Mute sets, relocated favourite follow sets, slash-command list (`7a2521b`, `6631b3e`, `400d157`) | Replaceable mute, favourite and command lists |
| NIP-78 | Kind 30078 requires AUTH (`6aeea60`) | AUTH before publishing kind 30078 |
| NIP-86 | Unallow, unban and claim methods (`5b99209`, `182a13e`, `62d5fed`) | The new methods, through existing authorization |
| NIP-92 | `imeta` on kind 0 (`a79e21d`) | Kind-0 `imeta` |
| NIP-A3 | payto (`dabfcb2…`) | Parse payto data without executing actions merely because an event advertises them |
| NIP-CD | Slash commands, new (`7b5ea85`, `400d157`) | Parse command data without executing actions merely because an event advertises them |

**5.2 Unimplemented-NIP classification.**
- **Scope:** resolve support for NIP-09, 10, 18, 25, 29, 47, 68, 69, 71, 72, B7, C7 and EE by tracing *callers and protocol tests*.
  - Inspect NWC (`internal/lightning`, `nwc.go`) and Blossom (`internal/blossom`) specifically before classifying them as gaps.
- **Priority order:** event deletion (09) and threading (10), signer and auth, media, then other surfaces operators already use.
- **Exclusions:** group (29) and MLS (EE) messaging, and marketplace/product features, stay documented exclusions unless they have a scoped integration and a conformance suite.
- **Delta @nips `5478be7`:**
  - **NIP-39** (`0046368`): unified verification text, with Bluesky and Discord added. Classify it for agent profile `i`-tag verification. Low priority.
  - **NIP-A3** `scruple` payto type (`6de9d24`): add it to the 5.1 A3 parser fixture.
  - **NIP-82** Software Applications / Zapstore (`8efedb1`): kinds 32267, 30063, 3063, 30267, 30509 and 10067. Tracked under 8.3 as an optional Nostr-native release channel, and as a candidate distribution format for plugins and skills (4.5).
  - **README** (`adf7c72`): the kinds table was removed in favour of the registry-of-kinds. Kind constants and 6.4's new rumor kinds must be checked against that registry, not the README.
- **Implementation rules:**
  - Use registry constants, the existing NIP handlers and shared validation. Do not add duplicate kinds or clients.
  - Compatibility changes to emitted events need a read-before-write rollout, with fixtures for both old and new shapes.

**5.3 FIPS sidecar v0.6.0.**
- **CI pin and artifacts.** The only remaining executable old FIPS pin is `.github/workflows/fips-real-daemon.yml` (`FIPS_REF: 80f8f965aa872296edbce84ade9949ece2596602`), a temporary v0.5-era compatibility pin also documented in `testing/fips/real-daemon/README.md`. Switch it to the peeled `v0.6.0` commit in `docs/parity/baseline.json` only when 5.3 lands the matching build and fixture changes atomically. Fix the `target/release` binary copy paths (`:90-95`) for the actual split-crate outputs. Prior CI results apply only to the old pin; they do not qualify v0.6.0.
- **Fixture identities:**
  - Move test identities out of YAML (`testing/fips/real-daemon/configs/node-{a,b}.yaml:3` set `nsec:`, which v0.6 refuses at start) into per-node persistent `fips.key` files with `node.identity.persistent: true`.
  - Write the key files to test-owned private directories.
  - Preserve the deterministic fixture pubkeys, and validate the exact upstream key-file encoding and config against the pinned daemon.
  - Never overwrite an operator's existing identity during migration.
- **Status sockets.** In `fips_control_client.go`, read core status and IPv6 adapter status from their own sockets. `tun_state`, `tun_name` and `effective_ipv6_mtu` (`:107-109`) now live on `control-ipv6tun.sock`.
  - Keep compatibility with older core responses only when the fields exist.
  - `FIPSStatusSummary` distinguishes unavailable adapter status from zero values.
  - It reports permission denied separately from not running.
- **Socket path and permissions.**
  - An explicit path wins, then the documented v0.6 paths (`:560-575`).
  - Never chmod or chown a live socket to regain access. v0.6 requires the socket owner to be root, the same user, or the `fips` group, so document group membership instead.
- **Traversal policy.** Keep explicit config peer permission and the v0.6 `configured_only` default. Test intentionally open rendezvous only in isolated fixtures.
- **Unchanged framing.** Keep DM/ACP framing and advert versions as they are (`FIPSApplicationProtocolVersion = 1`, `FIPSOverlayAdvertVersion = 1`).
- **Advert admission.**
  - Verify that admission runs hash, signature, author and time checks before publishing into peer state.
  - Enforce expiration, deletion and replaceable ordering at the state owner.
- **Framing hygiene:**
  - Consume declared payloads for unknown types.
  - Reject non-empty ping/pong and oversized or truncated frames, per spec.
  - Close accepted connections on listener shutdown before waiting.
- **Timing:**
  - Keep bounded transport I/O deadlines and backoff. No timeout ever equals ACP completion.
  - Replace the integration readiness sleeps (`fips_integration_test.go:129-140,652-660`) with daemon/control readiness notifications or a harness-owned readiness handshake.
  - Review the hard-coded 30s holepunch answer timeout (`holepunch/manager.go:157`) as a deadline, not a completion signal.
- **Ownership.** The existing FIPS sidecar stays the owner of routing, link/session encryption and DNS. No migration to the native datagram API (see `docs/protocols/fips-native-datagram-evaluation.md`).

**Verify:**
- Tests:
  - `TestAdvertRejectsInvalidSignature`
  - `TestAdvertDeletionAndReplacement`
  - `TestStatusAdapterSocketUnavailable`
  - `TestListenerCloseUnblocksReaders`
  - `TestFIPSConfiguredOnlyRejectsUnconfiguredPeer`
  - a wire fixture for each changed NIP
- Commands:
  - `go test -race ./internal/nostr/...`
  - `go test -race -tags experimental_fips ./internal/nostr/runtime ./cmd/metiqd`
- CI: the mandatory two-node `fips-real-daemon` job verifies identity persistence, DNS priming, ACP result/cancel, adapter status, and refused unconfigured traversal.
- Manual: upgrade a disposable v0.5 instance using the upstream migration guide, and confirm its pubkey is unchanged.

---

### Phase 6 — Client contract, native clients, and remote access · gate ☐

**Dependencies:**
- The existing v4 contract, for the Go client, the contract and the native clients (6.1, 6.2, 6.6).
- The Phase 4 vaults and Phase 5 transport gates, for remote access (6.3–6.4).
- Phase 2 features are discovered at runtime, not assumed.

**6.1 Public Go client — `pkg/metiqclient/{client,connect,subscription,chat}.go`.**
- **Scope:** the Go client for the CLI (2.2b) and in-repo Go consumers. Desktop apps do not link it (D1). Its behaviour rules below are **normative for every client**; the 6.2 contract restates and tests them.
- **API:**
  - `Dial(ctx, Options) (*Client, error)` blocks for challenge → connect → a validated `hello-ok`.
  - `Call(ctx, method, json.RawMessage) (json.RawMessage, error)` blocks for the matching response or context cancellation.
  - `Subscribe(ctx, SubscriptionSpec) (*Subscription, error)` delivers ordered events to consumers, plus explicit connection and resync state.
  - `Features() FeatureSet`.
  - `Close() error` is idempotent.
- **Options** supply the endpoint, protocol range, client metadata, role, scopes, capabilities, a credential provider and a context-aware device signer.
- **CLI migration:**
  - Port the existing CLI challenge/request handling (`cmd/metiq/gateway_ws_client.go:63-96`) into the shared client.
  - Preserve the `gatewayWSCall` and `resolveGatewayWSURL` signatures, the CLI bootstrap precedence, the CLI protocol range, and the output and error shapes.
  - Native clients request `[4,4]`.
- **v4 delta fields** *(from the `6462ce248` refresh)*:
  - Decode the 2.6 chat fields (`yielded`, `errorKind`, `status.phase`, `localModelMayStillBeFinishing`) as optional, and tolerate their absence.
  - Use `chat.history` delta mode (`deltaCursor`/`knownState`) for reconnect reconciliation when `Features()` advertises it. Otherwise fall back to a full history fetch.
- **Device signing:**
  - Extract the canonical v3 payload and public-key ID routines from `internal/gateway/ws/device_auth.go:43-57` into a new `internal/gateway/protocol/device_auth.go`.
  - The server keeps legacy v2 verification and admission.
  - Before landing shared signing vectors, verify the exact token selection, timestamp units, allowed client ID/mode, and node grant behaviour against `ws/runtime.go`. The audit flagged that the web UI sends `type:'request'` while frames are `"req"`, so check the mapping.
- **Concurrency model:**
  - One read goroutine demultiplexes matching responses from push frames.
  - Writes are serialized, and request IDs are generation-scoped.
  - Pending requests, decoded frames and event buffers are bounded. Keep the CLI's 16 MiB handshake read ceiling.
- **Failure handling:**
  - Malformed response state, or delivery overflow, invalidates the generation and surfaces resync, never silent event loss.
  - Context cancellation discards a pending waiter, not an already-committed server mutation.
  - Connection loss fails in-flight operations with an indeterminate outcome if they were sent. Never replay mutations.
- **Reconnect** (owned by the desktop):
  - Back off on transient errors.
  - Stop on trust, auth or protocol failure pending explicit action.
  - Resubscribe before refreshing affected read models.
- **Read-model sync:**
  1. Subscribe and buffer.
  2. Fetch authoritative snapshots.
  3. Apply events with any available version or ID fencing.
  - Where no snapshot watermark exists, treat change events as invalidations and re-read after the buffered batch.
- **Chat previews:**
  - Key previews on `(sessionKey, runId)`.
  - Drop `seq <= last`, and treat gaps as legal coalescing.
  - Apply `replace`.
  - Retain the first terminal state until reconciliation.
  - Never mark a disconnected run successful. Reload history, and keep unconfirmed output labelled interrupted.
- **Capability checks.** Use advertised features, granted scopes and server errors, not optimistic assumptions about pairing or method availability.

**6.2 v4 client contract and conformance — `docs/protocols/gateway-v4-client-contract.md`, `docs/protocols/schema/gateway-v4/**`, `internal/gateway/protocol/contract/` *(new)*.**
- This replaces the earlier C ABI / `cmd/libmetiq` design (D1, amended 2026-12-18).
- Desktop apps implement v4 natively. What every client shares is this contract, plus a test suite each one must pass against a real `metiqd`.
- **Schema** (generated, then reviewed):
  - **Coverage:**
    - frames (`req`/`res`/`event`), `connect.challenge`, `ConnectParams` and `HelloOK`;
    - the `chat` event union, including the 2.6 fields;
    - the desktop method slice: `events.subscribe` and its unsubscribe, `chat.send`, `chat.history` (including delta mode), `chat.abort`, `sessions.list`, `exec.approval.list` and `exec.approval.resolve`;
    - the approval events;
    - the 2.7 pairing surface.
  - **Generation:**
    - Seed it from the Go structs with the existing `github.com/google/jsonschema-go` dependency (`go.mod:23`).
    - Then hand-curate discriminators, unions, `RawMessage`/`any` payloads, omitted vs null vs empty, and the rule that requests are strict while responses are tolerant.
    - Reflection is a starting point, not the source of truth. `internal/gateway/protocol/schemas.go` is only a name list today.
  - **Server check:** a Go test asserts that server encoder output validates against the schema, and that strict decoders reject what the schema forbids. A server change that breaks the contract therefore fails CI in the same PR.
  - **Client models:** Swift models may be generated from the schema. C uses hand-written codecs, tested against the same fixtures.
- **Signing vectors** (`vectors/device_auth_v3.json`):
  - **Canonical preimage** (`internal/gateway/ws/device_auth.go:43-73`): `v3|deviceId|clientId|mode|role|scopes|signedAtMs|credential|nonce|platform|deviceFamily`.
  - **Each vector holds:** synthetic Ed25519 keys, the raw public key, the `deviceId` (lowercase hex SHA-256 of the raw 32-byte key), the exact preimage bytes, and the signature.
  - **Cases:**
    - scopes in sent order, including reversed;
    - empty segments;
    - credential precedence `token` → `deviceToken` → `password` (first non-blank after trim);
    - Unicode-whitespace trim;
    - ASCII-only lowercasing of platform and deviceFamily, with non-ASCII preserved;
    - integer milliseconds;
    - the nonce equal in `auth.nonce` and `device.nonce`.
  - `TestDeviceV3SigningMatchesServer` consumes the same file.
- **FIPS derivation vectors.** npub → `fd00::/8` address cases, for native FIPS dialing (6.3).
- **Behaviour traces** (`traces/*.jsonl`). These are deterministic, scripted server sides. Each client ships a trace runner. They cover:
  - challenge and auth rejection, and the granted scopes;
  - a large `hello-ok` (16 MiB ceiling);
  - interleaved responses and events;
  - bounded buffers and overflow → resync;
  - reconnect → subscribe and buffer → re-read;
  - discarding stale generations;
  - no replay of indeterminate mutations;
  - chat: `seq` gaps, duplicates, `replace` including an empty clear (2.8), first terminal wins, and reconciling a missed terminal from history;
  - approvals changing while disconnected.
- **Live interop gate** (`client-conformance` CI). Each client runs the vectors, the traces and a live session against a built `metiqd` with isolated profiles:
  - **Clients:** the Go client (6.1), the C client (6.6-linux) and the Swift client (6.6-macos).
  - **Live session covers:** pairing, scopes, subscriptions, chat streaming, approvals, reconnect, and daemon-version skew (D10).
- **Node section.** Before either app advertises a command (7.4), freeze `node.invoke.request`, `progress`, `result`, cancel, receipt and artifact-upload shapes, with traces.
- **Change policy.** Any v4 wire change updates the schema, vectors and traces in the same PR. Additive optional response fields are allowed; requests stay strict.

**6.3 Full remote over FIPS.**
- **Listener.** Add an opt-in `experimental_fips` gateway listener in a new `cmd/metiqd/gateway_fips.go`.
  - Bind it to the configured node's exact FIPS IPv6 address, on separate port **1339** (1337 is DM/ACP and 1338 is control), never a wildcard.
  - Mount the same v4 WS handler, and preserve gateway authentication and admission.
  - No gateway principal is derived from a caller-supplied pubkey or envelope claim.
- **Dialing.** Reuse DNS priming and address derivation through a small shared FIPS dial helper (new `internal/nostr/runtime/fips_gateway_dial.go`), not pooled ACP frame connections.
  - **Native apps** implement the same derivation and DNS priming over the host FIPS interface, checked against the 6.2 FIPS derivation vectors. No in-process FIPS is required.
  - nostrc's in-process `libfipsnode` (no TUN) is a **non-goal for this release**. Its binding to the expected peer and its macOS support are unverified. Revisit it only for a concrete deployment need.
- **Transport security** *(corrected; critique #5 / Q-A)*.
  - **No TLS pinning.** FIPS FSP sessions are already end-to-end encrypted (Noise XK) and bound to npub identities (`fips/docs/reference/security.md:525`, `fips/docs/design/fips-session-layer.md:21`), and the FIPS address is derived deterministically from the npub. TLS pinning would duplicate that guarantee and add certificate generation, pin UX and rotation protocol for nothing.
  - **Client side:**
    - Dial plain WS only to the address derived from the **expected** server npub stored in the profile (`peer_pubkey`).
    - Verify the derivation through the shared helper before sending any credentials.
    - Disable proxies and redirects for FIPS profiles.
  - **Server side:**
    - Record the authenticated peer npub from the remote FIPS address (the same `ResolveIdentity` path as `FIPSListener`) as transport metadata.
    - Authority still comes only from gateway device pairing and scopes. A peer npub alone grants nothing.
- **Fail closed** on:
  - an absent sidecar or interface,
  - a DNS or derivation mismatch,
  - an unauthorized peer.
  - Local WS remains available in every case.
- **Other modes.** Unencrypted WS is allowed only on loopback **or to a verified FIPS peer address**. Explicit standard remote WSS uses normal certificate and hostname validation.
- **Key rotation.** Server identity is the npub. Changing it requires an explicit profile update by the user. Never auto-trust a new npub from discovery.

**6.4 Relay chat without FIPS.** Reuse the approved Nostr identity, signed discovery, and the existing NIP-17/NIP-44 gift-wrap machinery. Add a versioned private application-event contract, not a JSON-RPC bus.
- **Daemon side (new files):** `internal/nostr/runtime/remote_chat.go`, `cmd/metiqd/remote_chat.go`, `docs/protocols/metiq-remote-chat-v1.md`.
- **Client side:** app-native, in 6.5. This spec freezes everything a client needs (kinds, payloads, sender authorization, limits) before any client is qualified.
- **Event kinds** *(resolved; critique #9 / was Q2)*:
  - Register **new** application rumor kinds in cascadia-nips before enabling interoperability.
  - Do not reuse nostrc/Groundhog kinds 1200/1201/1202 (`gnome/groundhog/src/app/gh-agent-event.h:8-11`). Those are plain, unencrypted agent-activity kinds with a 4096-byte JSON cap and no gift-wrap handling, so reusing them would change their semantics.
  - A later, optional public-activity projection to 1200–1202, with a Groundhog renderer, is out of scope here.
- **Events:**
  - `chat_input`: client message ID, paired session reference, text.
  - `chat_run`: message ID where applicable, session reference, server run ID, sequence, v4 chat state, and a bounded text snapshot for deltas and terminals.
- **Encryption and filters:**
  - All application fields sit inside encryption.
  - Outer gift-wrap filters use recipient routing, supported kinds and bounded history.
- **Trust:**
  - Signed plaintext discovery is never a credential.
  - The client must choose and verify the expected server pubkey.
  - The daemon maps the authenticated inner sender to an explicitly authorized Nostr principal, and resolves session ownership before admission.
- **Idempotency:**
  - Reuse durable ingress idempotency, or add a transactional unique ingress receipt coupled to turn acceptance.
  - Duplicate event IDs, or a repeated message ID from the same sender and session, cannot create a second turn.
  - On restart, restore pending receipts without automatically repeating an ambiguous accepted run.
- **Output delivery:**
  - Publish sequenced snapshots under the existing size and rate policies, rather than requiring every token delta to survive relay delivery.
  - A newer snapshot supersedes older non-terminal text. The first terminal wins.
  - Persist the authoritative terminal projection with the run, and reuse the existing event publisher for recovery.
- **Relay semantics:**
  - Relay OK confirms relay acceptance only.
  - EOSE marks the backfill transition, not chat completion.
  - Enforce NIP-11/NIP-65 relay selection and NIP-42.
  - Check OK and CLOSED outcomes.
  - Validate events and signers.
  - Use bounded time windows that tolerate gift-wrap timestamp randomization.
  - Deduplicate, and clean up subscriptions.
- **Missed terminal.** Show stale/unknown state. Reconcile through bounded encrypted backfill or full gateway history, never by polling or resending chat.
- **Scope limits:**
  - Relay mode offers only authorized chat and its output. No secret access, exec approval, node invocation or arbitrary configuration.
  - If an approval is needed, require an already-authorized gateway client. No implicit allow.
- **Spec freeze.** `docs/protocols/metiq-remote-chat-v1.md` must freeze the exact kind assignments, version, fields, limits, retention and fixtures before the relay surface ships.

**6.5 Relay chat v1, client side** *(app-native; D1 amended)*. Client logic is not linked from Go.
- **Linux:** nostrc, statically linked (D5):
  - the relay pool (`libnostr` simple pool: CLOSED recovery, NIP-42 AUTH, dedup ring);
  - the NIP-44/59/17 helpers;
  - the NIP-46 client;
  - the NIP-55L signer client (the `nostr-gobject` signer proxy; Groundhog `gh-signer-nip55l.c`).
- **macOS:** qualify these candidates in order:
  1. `nostr-sdk-swift` (Nostr Dev Kit; UniFFI XCFramework; 0.45.2);
  2. `nostr-sdk-ios` (pure Swift);
  3. a thin nostrc module-map wrapper.
  - **Qualification means all of:**
    - both arches;
    - a signed, notarized build;
    - the custom rumor kinds from 6.4;
    - external signer or NIP-46 custody, with no raw key handed to the SDK unless the user chose a local key;
    - the fixtures below.
  - If none qualifies, macOS relay chat is a documented v1 exclusion. It never blocks local operator chat.
- **Fallback** (a separate decision, not the default): a small out-of-process Go helper that reuses daemon relay code behind a narrow local IPC, with a signer interface that never needs the raw key. It is never an in-app archive.
- **Each client owns:**
  - the relay pool;
  - NIP-11/NIP-65 selection;
  - NIP-42 AUTH;
  - EOSE-aware backfill → realtime;
  - gift-wrap wrap/unwrap and sender verification;
  - dedup by event ID and application message ID;
  - subscription cleanup.
  
  Relay OK is not turn acceptance, and EOSE is not completion.
- **Rejected as the contract:** making the local `metiqd` the app's relay endpoint. It breaks the no-local-daemon case. It is acceptable only as an optional mode for users who already run a daemon.

**6.6 Native gateway clients** (one per desktop; no Go runtime in either app).
- **Linux — `apps/linux/src/client/` (C, GLib):**
  - libsoup3 `SoupWebsocketConnection`, on the app's owning `GMainContext`.
  - json-glib codecs, or nostrc's jansson-based libjson.
  - libsodium Ed25519 for the device key, with the key held through libsecret (D9).
  - Follow nostrc Groundhog's transport patterns (`gnome/groundhog/src/net/gh-relay-soup.c`): async connect, state checks, `send_text`, queue-to-owner-context, GTask and GCancellable.
  - Expose a GObject API (`MetiqClient`, `MetiqSubscription`), so Vala can consume it through a VAPI if wanted.
- **macOS — `apps/macos/Sources/MetiqKit/` (Swift package):**
  - `URLSessionWebSocketTask`.
  - `Codable` models, generated from the 6.2 schema where useful.
  - CryptoKit `Curve25519.Signing`, with the key in Keychain (D9).
  - An actor-owned connection, handing off to a `@MainActor` store.
  - Reference: openclaw `apps/shared/OpenClawKit/.../GatewayChannel.swift` (pure Swift, no FFI).
- **Both clients:**
  - implement the 6.1 behaviour rules;
  - pass the 6.2 gate on both arches;
  - pin protocol `[4,4]`.
- **Out of scope:** generic typed RPC for every advertised method. Each app types only the methods it ships; the advertised catalog is not a checklist.

**Verify:**
- Tests:
  - `TestV4HandshakeAndInterleavedEvents`
  - `TestDeviceV3SigningMatchesServer`
  - `TestReconnectDoesNotReplayMutation`
  - `TestChatSequenceCoalescingAndReplace`
  - `TestSubscriptionOverflowNeedsResync`
  - the 6.2 signing vectors and behaviour traces, run by the Go, C and Swift clients
  - `TestFIPSGatewayRejectsDerivationMismatch`
  - `TestFIPSPeerNpubGrantsNothing`
  - client-side relay fixtures for each 6.5 client (EOSE transition, OK false, CLOSED reasons, AUTH challenge, duplicate event)
  - `TestRemoteChatDuplicateIngress`
  - `TestRemoteChatEOSEIsNotTerminal`
  - `TestRemoteChatRejectsUnauthorizedSender`
- CI: `client-protocol`, `client-conformance`, `remote-fips-v4`, `remote-relay-chat`.
- Commands: run the Go race tests for the client, gateway and relay packages, and run the 6.2 conformance gate on native Linux and macOS runners, on both arches.
- Relay fixtures use explicit EVENT/EOSE/OK/CLOSED/AUTH, never sleeps.

---

### Phase 7 — Native desktop and node capability delivery · gate ☐

**Dependencies:**
- the Phase 6 client contract and native clients (6.2, 6.6),
- the Phase 4 vault and policy (4.1–4.2),
- the Phase 8 lifecycle API (8.1),
- first-run trust (D8).

GTK and Swift proceed independently. Each app ships once its 6.6 client passes the 6.2 gate.

**7.1 Linux app — `apps/linux/`.**
- **Layout** (all new): `CMakeLists.txt`, `src/{main,window,models,identity}.c`, `src/client/*` (6.6), `src/node/*` (7.4), `src/relaychat/*` (6.5), `ui/window.blp`, `ui/window.ui`.
- **Structure:**
  - A C `AdwApplication` with an `AdwNavigationSplitView`.
  - A session `GListModel` feeding a `GtkListView`.
  - A native composer, connection status, and an approval dialog.
- **Reuse from nostrc Groundhog:**
  - Model and Blueprint patterns: `gh-window.c`, `gh-conversation-store.c:43-71`, `gh-conversation-view.c:747`.
  - GNotification: `gh-notifier.c`.
  - Optional StatusNotifierItem: `gnome/common/gn-status-notifier.[ch]`.
  - Background portal: `gh-background.c`.
  - Integrate via a pinned dependency on nostrc's installed pkg-config libraries (`nostr-gobject-1.0`, `nostr-gtk-1.0`, `libnostr`), or via audited, license-attributed source reuse. Never a developer-local path.
- **Build:**
  - The CMake build links the native client (6.6), nostrc (static, D5), libsoup3, json-glib and libsodium. No Go toolchain is needed.
  - Baseline minimums: GTK ≥4.14, libadwaita ≥1.5, GLib ≥2.80.
  - Compile `.blp` to `.ui`, and verify the committed fallback resources.
  - Vala is optional, via a VAPI for the `MetiqClient` GObject API, never an alternate client implementation.
- **Threading:**
  - Use `g_main_context_invoke_full`, or an equivalent queued handoff, to the one owning main context.
  - All widget and model mutation happens there.
- **Node capture via portals** *(added)*:
  - Screen: the `org.freedesktop.portal.ScreenCast` and `Screenshot` portals over PipeWire.
  - Camera: the `org.freedesktop.portal.Camera` portal.
  - Microphone: PipeWire.
  - Capture via GStreamer.
  - Consent is foreground and explicit.
- **Tray:** absence of a tray does not prevent using the app. Notifications and normal window activation always work.
- **Packaging:** D5.

**7.2 macOS app — `apps/macos/`.**
- **Layout:** `Package.swift`, `Sources/MetiqApp/{MetiqApp,AppStore,NodeCoordinator,IdentityStore,ServiceController}.swift` and the `Sources/MetiqKit/` client package (6.6).
- **Structure:**
  - SwiftUI session/chat and approval views, plus an AppKit status item (`LSUIElement`, macOS 15 minimum).
    - openclaw raised its minimum to macOS 26.2 at `6462ce248`. Metiq deliberately keeps 15 for reach. Any API that needs 26 is gated with `if #available`, never by raising the floor.
  - No C module map for the gateway client: `MetiqKit` is pure Swift. A module map appears only if 6.5 qualification selects a C or Rust relay library.
  - An actor-owned connection and a `@MainActor` store.
  - Reference: openclaw `apps/macos/Sources/OpenClaw/{MenuBar,StatusMenuController}.swift` and `apps/shared/OpenClawKit` `ChatTransport.swift`/`ChatViewModel*.swift`.
- **Platform services:** Keychain, AVFoundation, ScreenCaptureKit, and the platform speech and audio permissions.
- **Notifications:**
  - A notification triggers session navigation by intent.
  - Never authorize execution from an unverified or stale notification action.
- **Canvas:** an isolated, restricted web view for canvas content only. Chat, sidebar and approvals stay native.
- **Signing:** TCC usage strings and entitlements (camera, audio-input, screen capture) are declared for signed builds (8.3).

**7.3 App state and lifecycle** (both apps).
- **What each app owns:** profiles, the selected session, ephemeral run previews, pending approval IDs and node consent.
- **Profiles:**
  - Persist non-secret profile fields only: `schema_version`, UUID `id`, `transport` (`local`, `fips` or `relay-chat`), `endpoint`, `peer_pubkey` (required for `fips` and `relay-chat` profiles; it is the server identity per 6.3), and an opaque `credential_ref`.
  - The profile schema and lifecycle contract are written once in a new `docs/clients/native-app-state.md` and shared by both apps (index row 7.3).
  - Secrets live in the vault or signer only.
  - Default to local on first run.
  - No pairing or identity creation without consent.
- **No persistent transcript cache in v1.**
- **Generation fencing.** On an endpoint or session change, increment the generation, cancel old operations, and discard callbacks that target previous generations.
- **Approvals:**
  - Reconcile pending approvals via a list call after subscribe or reconnect.
  - Resolution is an explicit existing gateway action (`exec.approval.resolve`).
  - Stale or duplicate actions refresh, instead of silently succeeding.
- **Distinct states:** disconnected, loading, permission-denied, unsupported and locked are each presented separately.
- **Lifecycle** *(added; critique #10)*:
  - **Window close does not quit.** The operator subscriptions and the node connection survive while the app runs in the background:
    - Linux: a `GApplication` hold, plus the background portal and autostart, as in `gh-background.c`.
    - macOS: the `LSUIElement` status item.
  - **Explicit Quit** (tray/menubar Quit or `Ctrl/Cmd+Q`) runs these steps in order:
    1. Cancel in-flight node captures. Each one completes as `cancelled`, which is reported to the daemon as `node.invoke.result` failure.
    2. Leave pending approvals unresolved on the daemon. They are never auto-denied or auto-allowed, and other clients can still resolve them.
    3. Close the operator and node connections, and wait for their closed state before process exit.
  - **No connected client.** Approvals stay queued daemon-side (`exec.approval.list`). The next connected client surfaces them on reconcile.
  - **Tests:** `QuitDuringCaptureReportsCancelled` (GTK and Swift harnesses) and `ApprovalsSurviveClientRestart`.

**7.4 Node runtime** (native, per app).
- **New code either way.** `internal/nodeclient` today only applies pending-surface actions (`pending_surface.go`).
- Each app adds a node connection owner on its 6.6 client: `apps/linux/src/node/` and `apps/macos/Sources/MetiqKit/Node/`.
- **Invocation lifecycle.** Each `node.invoke.request` that passes the admission checks below goes to the app's platform adapter.
  - Progress maps to `node.invoke.progress`, and completion to `node.invoke.result`.
  - A server `node.invoke.cancel`, a deadline or quit cancels the adapter, which still reports `cancelled`.
  - A completion that arrives after the deadline is dropped.
- **Binary payloads.** Captures never cross as JSON.
  - The adapter writes to an app-owned, private (`0700`) staging directory.
  - The node then uploads through the gateway artifact/attachment contract and deletes the staging file.
  - Verify that an upload method and size limits exist before advertising any capture command. Current artifact handlers are list/get/download only (`cmd/metiqd/control_rpc_workspace_surface.go:112-117`).
- **Contract first.** The node section of 6.2 (request, cancel, result, receipt, artifact) and its traces must pass before either app advertises commands.
- **Separation:** the node has its own role, token and connection, distinct from the operator.
- *Delta @`6462ce248`:* upstream added these node commands:
  - `camera.ptz.*`;
  - `desktop.stream` (WebRTC);
  - Codex and Claude session catalogs (`claude.sessions.*`, `codex.sessions.*`).
  
  They are `deferred` beyond v1. `desktop.stream` needs its own threat model before planning.
- **Advertised commands.** Declare only implemented local handlers and negotiated, locally enabled capabilities:
  - camera list, snap and clip,
  - screen snapshot and record,
  - foreground voice capture and stop,
  - isolated `canvas.*` operations supported by the daemon schema.
- **Results:**
  - Capture portable metadata and results through the existing `node.invoke.progress`/`result` and artifact contracts.
  - A command with no verified wire and size contract stays unadvertised until that contract lands.
- **Not enabled:** native `system.run` and computer automation are not enabled as a side effect.
- **Before dispatch, require all of:**
  - confirmed server pairing,
  - the effective command allowlist,
  - local consent,
  - a valid invocation and deadline.
  - Bound data and duration per command.
  - `Reconcile` (`internal/gateway/nodeconnect/reconcile.go:104`) stays capability reconciliation. Admission is verified at the WS/runtime boundary.
- **Deduplication and reconnect:**
  - Deduplicate by invocation ID for the connection/session.
  - Retain terminal receipts for the server's pending window (`node.pending.*`).
  - On reconnect, reconcile stale pending work without replaying screen, camera or mic capture.
- **Cancellation and revocation:**
  - Cancellation stops capture and frees portal/session resources.
  - A revoke or OS denial reports failure, and removes the unavailable commands on re-admission.
- **Bridging:** node requests go to native platform adapters, with no OS permission workarounds.

**7.5 Identity and lifecycle UI.**
- **Identity:**
  - Linux: NIP-55L D-Bus app identity and typed approval events (`org.nostr.Signer`; client pattern `gnome/groundhog/src/identity/gh-signer-nip55l.c`).
  - Both platforms: NIP-46, with validated peer and correlation; explicit vault-mediated local signing if selected.
  - Use distinct namespace keys per profile and role.
- **Service controls:**
  - Invoke the installed CLI by absolute, verified path (`metiq daemon … --json`, 8.1), and consume structured results.
  - "Verified" is defined in D10.
  - A remote profile can never start, stop or install a local service implicitly.

**Verify:**
- Tests:
  - GTK model tests, plus the 6.2 trace runner for the C client
  - Swift `MetiqKitConformanceTests` (6.2 vectors and traces) and `ChatStoreTests` (Swift Testing)
  - `TestNodeRejectsPendingPairing`
  - `TestNodeDuplicateInvokeDoesNotCaptureTwice`
- CI: `linux-native` and `macos-native`, on both architectures.
- Manual:
  - keyboard-only navigation, accessible session selection and focus
  - a narrow window
  - menu or tray unavailable
  - approval of an expired request
  - vault locked
  - permission denial and revocation
  - live streaming replacement and reconnect
  - signed builds requesting real camera, screen and mic permission
  - GNOME HIG review of the GTK app

---

### Phase 8 — Services, signed releases, and one-shot install · gate ☐

**Dependencies:**
- Service work (8.1) starts after Phase 0.
- The public release combines 8.1 with the required platform packages and the end-to-end tests from Phase 7.
- A Windows native GUI is out of scope (D7); Windows CLI and daemon delivery are in scope.

**8.1 Service owner — new `internal/daemonservice/{service,systemd_linux,launchd_darwin,scm_windows}.go` (+ `cmd/metiqd/service_windows.go`).**
- **Operations:** OS-specific install, uninstall, start, stop, restart and status.
- **Per-platform backends:**
  - **Linux:** systemd **user** units, reconciling `scripts/systemd/metiqd.service`.
  - **macOS:** a LaunchAgent in the logged-in GUI domain. None exists today.
  - **Windows:** a real SCM service, through a platform service entry point in `metiqd`, with explicit elevation and a restricted service identity.
- **Windows service rules:**
  - Install requires an explicitly supplied service-accessible bootstrap/state location. Do not copy interactive user secrets into a system account.
  - The default one-shot install supports non-elevated CLI, daemon and manual onboarding.
  - Opt-in service registration fails clearly without elevation or a configured service identity.
- **Unix rules:** no root system unit, and no automatic linger.
- **Arguments and secrets:**
  - Pass absolute arguments, with no shell interpolation.
  - Preserve user-owned config and log paths.
  - Never put tokens in arguments or service descriptors.
- **Stop semantics.** A supervisor stop must reach the daemon's normal cancellation/wait boundary, including a Windows SCM stop.
- **CLI surface:**
  - Preserve existing manual daemon behaviour, using the build-specific process code from 0.5.
  - Add top-level `--service` and `--json` options to `metiq daemon`. Existing flags and aliases (`register-service`, `unregister-service`) remain accepted.
  - Service `install` registers.
  - `start` starts.
  - `uninstall` stops and unregisters without deleting data.
  - Service status distinguishes `not-installed`, `stopped`, `starting`, `running`, `failed` and readiness-unknown.
- **Installer flow.** Installers explicitly request a start after onboarding and preflight succeed.
- **Conflicts.** Reject conflicting manual and supervised instances on the same state directory.

**8.2 Release producer** — new `.github/workflows/release.yml`, triggered on protected version tags.
- **Build:** target-matched `metiq` and `metiqd` from one commit, for linux, darwin and windows × amd64 and arm64.
- **Desktop builds:**
  - the GTK desktop app per Linux arch, as deb and rpm (D5);
  - a signed, notarized macOS app, either per arch or universal with both slices signed.
- **Published artifacts:**
  - CLI bundles
  - Linux desktop packages
  - a macOS app disk image
  - a Windows CLI/daemon archive
- **System requirements** are declared in the package metadata before installation.
- **Signing:**
  - macOS: Developer ID signing, notarization and stapling. Reference: openclaw `scripts/{codesign-mac-app,notarize-mac-artifact,create-dmg}.sh`.
  - Windows: Authenticode on the executables.
  - All platforms: detached release-manifest signing.
  - Signing happens after test and assembly, and signing secrets stay confined to protected jobs.
  - Checksums are computed on the final signed bytes.
- **New scripts:** `scripts/release/{assemble,sign-manifest}.sh`.

**8.3 Release trust.**
- **Manifest.** A signed, versioned manifest with exact fields:
  - `schema_version`, `tag`, `commit`;
  - `artifacts[]`, each with `name`, `os`, `arch`, `component`, `size`, `sha256`.
- **Signature.** Sign the exact manifest bytes with a pinned RSA/SHA-256 release key, verifiable through OpenSSL on Unix and .NET RSA on Windows.
- **NIP-82 release events** *(optional, delta from nips `8efedb1`)*:
  - In addition to the signed manifest, publish NIP-82 events from the release identity: kind 30063 (release), kind 3063 per artifact (with `x` sha256), kind 32267 for the app, and kind 30509 linking the Developer ID / Authenticode certificate to the Nostr key.
  - The updater may *discover* releases through NIP-82, using EOSE-aware subscriptions on the release relays (kind 10067). Install trust still comes only from the pinned manifest signature.
  - A NIP-82 event never authorizes an install on its own.
- **Bootstrap trust:**
  - Trust starts with the installer obtained through the official HTTPS distribution channel, or an independently verified copy.
  - Do not claim that artifact signatures protect arbitrary modified installer text.
- **Keys:** pin the public keys in the installers and the updater, and overlap trusted keys during rotation.
- **Rejections:**
  - unexpected tags,
  - duplicate entries,
  - unsafe asset names,
  - missing artifacts,
  - hash or size mismatches.
- **Versions:**
  - Refuse silent downgrades below the installed version.
  - Support explicit, locally retained rollback.
- **Publication:**
  - Gate final publication on all required jobs and assets, then promote the release to `latest`.
  - No half-published release qualifies.
- **Identity:** all of this uses the single release identity from D4.
- **Docs:** a new `docs/install/signed-releases.md`.

**8.4 Installers and updater** — `scripts/install.sh`, `scripts/install.ps1`, `internal/update/checker.go`, `cmd/metiq/admin_ops_cmd.go`.
- **Entry points:** keep the shell and PowerShell one-shot entry points.
- **Download hardening:** use `curl --proto '=https' --tlsv1.2` (as openclaw does).
- **Install flow:**
  1. Resolve an explicit tag, or the authenticated release `latest`.
  2. Preflight tools and platform.
  3. Fetch the manifest, its signature and the chosen artifacts over HTTPS.
  4. Verify before extraction, rejecting traversal and symlink escapes.
  5. Stage a complete version under the target prefix.
  6. Switch the CLI and daemon as one generation.
- **Install now ships `metiq` as well as `metiqd`.** Today only `metiqd` is installed (`install.sh:105`).
- **Activation:**
  - Use same-filesystem staging and an atomic active-version pointer or launcher appropriate to each OS.
  - If Windows files are locked, stop the owning service first, or fail without changing the active generation.
- **Locking and rollback:**
  - Use a per-prefix install lock.
  - Retain one prior verified version.
  - Restore it if activation, start or health fails.
- **Flags:**
  - Keep `--prefix`, the tag flag and the legacy systemd flags.
  - Add symmetric `--no-service`, `--no-onboard` and `--desktop` options. The Windows desktop distribution follows the newer MSIX plan; preserve the CLI install path.
  - Dry run performs no network access, writes, PATH mutation, service change or secret creation.
- **Default install is per user.** Never elevate automatically.
- **Desktop app install** is explicit, or an interactive choice on Linux and macOS. Unsupported dependency combinations still allow a CLI-only install.
- **Configuration and onboarding:**
  - Preserve an existing `.env` and bootstrap. Create defaults only on a fresh install, with private permissions.
  - Run the existing setup/onboarding (`metiq onboard`, `cmd/metiq/registry.go:72`) after verification for CLI installs. Under DD3, the planned desktop wizard (W8.2) is a second client of the same `setup.*` RPCs via the private handoff (W2.1), not an independent config writer.
  - Unattended installs print the next command and leave unconfigured services stopped.
  - Fix the `$(dirname "$0")` unit path (`install.sh:194`) by delegating unit installation to `metiq daemon install --service`.
- **Uninstall** removes only owned packages, launchers and the service. It preserves config, secrets, sessions and user-added files.
- **Updater:**
  - Point `metiq update` (`admin_ops_cmd.go:40-65`) at the same manifest verification, staging and rollback flow.
  - Add the gateway `update.hold` method here (moved from 2.1): a persisted hold policy honoured by the updater and by the macOS app's self-install.
  - Never invoke an unverified remote script.
- **CI:** extend `install-smoke.yml` beyond its linux/amd64 dry-run.

**Verify:**
- Tests:
  - `TestServiceInstallIdempotent`
  - `TestServicePathsWithSpaces`
  - `TestReleaseManifestBadSignature`
  - `TestInstallRejectsUnsafeArchive`
  - `TestUpgradeRollbackKeepsConfig`
  - `TestDryRunNoSideEffects`
- CI: `release-build`, `release-sign`, `installer-e2e` across all six targets, `macos-notarization`, `windows-authenticode`, `release-promote`.
- Scenarios: fresh install, rerun, mismatched checksum, incomplete release, upgrade with a running service, restart failure, rollback and removal.
- Manual:
  - Install from stdin on Linux and macOS.
  - Run the installer from a non-admin Windows shell.
  - Verify the elevated Windows service path with a dedicated account.
  - Confirm every install runs `metiq version` and starts the matching daemon.

---

## 5. File-by-file impact

Paths under new directories are proposed ownership boundaries. Where the evidence supplies only a package directory, use the named new file, or locate the existing symbol before modifying it. Before enabling a new handler, adapter or capability, the phase review must replace any package-level entry with exact paths in the corresponding Beads issue. That applies especially to:
- moved upstream CLI declarations,
- current daemon dispatch owners,
- memory store implementations,
- vendor-specific protocol contracts.

| Phase | Files | Changes and ordering |
|---|---|---|
| 0 | `cmd/paritygen/main.go`, `cmd/paritygen/descriptor_source.go` *(new)*, `cmd/paritygen/main_test.go`, `scripts/refresh-parity.sh` | Revision-pinned reader and layout selection, row scanner, fixtures, cwd-safe wrapper. Land the parser and tests before regenerating. |
| 0 | `docs/parity/baseline.json` *(new)*, `docs/parity/README.md`, `gateway-triage.json`, `cli-classifications.json`, `gateway-method-parity.json`, `cli-parity.json`, `cmd/metiqd/testdata/parity/core_method_surface_deviations.json` | Commit the baseline, triage and generated outputs together. Update `core-deviations.json` and `control-transport-deviations.json` only for real accepted architectural changes, including the separate remote scope. Never whitelist a broken handler. |
| 0 | `internal/agent/chat_anthropic.go` | Remove the `/tmp` dump (0.4) first. |
| 0 | `cmd/metiq/daemon_cmd.go`, `cmd/metiq/daemon_process_{unix,windows}.go` *(new)*, `.github/workflows/ci.yml` | Process-group split and Windows/darwin-amd64 build jobs (0.5). |
| 1 | `internal/agent/{chat_anthropic,chat_openai_responses,provider_stream,provider_stream_responses,agentic_loop,model_catalog,provider_registry,keyring}.go`, `reasoning_policy.go` *(new)*, `internal/plugins/providers/bridge.go` | Extend turn options and results together with the adapters. Add model policy, private tool-round replay, normalized usage, and profile-aware credentials. Apply equivalent mappings in verified Chat Completions and Gemini request builders. |
| 1 | `internal/config/file.go`, `internal/store/state/models_config.go`, `internal/store/state/session_runtime_metadata.go` *(new)*, `cmd/metiqd/main.go`, `cmd/metiqd/agent_run_orchestrator.go` | Parse the optional settings, persist the pinned fields and usage alongside existing turn records, and wire the runtime and memory paths. Make additive changes to session serialization and usage readers. |
| 1 | `internal/context/context_budget.go` *(new)*, `compaction_planner.go`, `session_memory_compact.go`, `token_budget.go`, `internal/agent/context_preflight.go`, `bootstrap_files.go`, `internal/agent/toolbuiltin/session_search.go` *(new)* | Shared budget and compaction admission, authorized recall, and workspace bootstrap. Extend the existing session writer and checkpoint call sites; do not add a second store. |
| 1 | `cmd/metiqd/memory_maintenance.go`, `internal/memory/compaction_triggers.go`, `internal/memory/maintenance_wakeup.go` *(new)* | Replace the ticker with commit notifications and scheduled maintenance. Wire every concrete durable-counter `Store`. |
| 2 | `internal/gateway/methods/{method_registry,schema_methods,schema_nodes}.go`, `internal/gateway/ws/runtime.go`, `cmd/metiqd/control_rpc_nodes.go`, `cmd/metiqd/control_rpc_parity.go` *(new)* | Registry, schema, real handler and scopes land atomically per method family. Mutations stay in their owning packages. |
| 2 | `cmd/metiq/registry.go`, `cmd/metiq/interactive_cmd.go` *(new)*, `internal/webui/src/js/{views,gateway-client}.js`, `operator-views.js` *(new)*, `docs/parity/protocol-v4-chat-streaming.md` | Working commands and views; documented `replace` and reconnect semantics, without a v4 bump. |
| 2 | `internal/gateway/channels/draft_stream.go`, `internal/plugins/sdk/api.go`, `cmd/metiqd/channel_reply_stream.go` *(new)*, `internal/extensions/<adapter>/*` | Serialized preview at reply delivery. Adapter changes go next to the handle implementations and their conformance tests. |
| 3 | `cmd/metiqd/agent_run_orchestrator.go`, `internal/agent/subagent/{orchestrator,registry}.go`, `internal/acp/backend.go`, `internal/acp/editorbackend/backend.go` *(new)*, `internal/editoracp/{server,protocol}.go` *(new)*, `cmd/metiq/acp_cmd.go` *(new)*, `internal/permissions/classification.go` | Unified local lifecycle, a real `BackendRuntime` adapter, and the editor stdio endpoint. CLI registration and backend activation land with policy tests. |
| 4 | `internal/sandbox/backend_registry.go`, `seatbelt_darwin.go`, `bwrap_linux.go` *(new)*, `internal/policy/conformance.go`, `internal/secrets/keychain_{darwin,linux}.go` | Enforcing drivers, probe vs config separation, native vaults. |
| 4 | `internal/plugins/hooks/claude.go`, `internal/plugins/registry/hook_events.go` *(new or extend)*, `internal/skills/skills.go`, `internal/skills/lockfile.go` *(new)*, `internal/plugins/installer/clawhub.go`, `internal/mcp/manager_connection.go`, `internal/mcp/server.go` *(new)*, `cmd/metiq/mcp_cmd.go` | Hooks with emitters, skill restrictions and provenance, MCP transports, callbacks and stdio server. |
| 5 | `.github/workflows/fips-real-daemon.yml`, `testing/fips/real-daemon/{configs/node-a.yaml,configs/node-b.yaml,README.md}`, `internal/nostr/runtime/fips_{control_client,transport,listener,advert,integration_test}.go`, `docs/protocols/acp-over-fips-v1.md`, `internal/nostr/nipXX/*` | Land the pin, config and harness atomically. Status, admission, lifecycle and framing regressions may land before the bump. NIP fixtures go in the existing packages and ingress paths. |
| 6 | `pkg/metiqclient/{client,connect,subscription,chat}.go`, `internal/gateway/protocol/device_auth.go`, `docs/protocols/gateway-v4-client-contract.md`, `docs/protocols/schema/gateway-v4/**` (schema, vectors, traces), `internal/gateway/protocol/contract/*_test.go` *(all new)*, `internal/gateway/ws/device_auth.go`, `cmd/metiq/gateway_ws_client.go` | Extract v3 signing, with server compatibility tests, first. `frames.go` and `version.go` are unchanged. |
| 6 | `internal/nostr/runtime/{fips_gateway_dial,remote_chat}.go`, `cmd/metiqd/{gateway_fips,remote_chat}.go`, `docs/protocols/metiq-remote-chat-v1.md` *(all new)* | Separate FIPS WS endpoint (npub-bound, no TLS pin), and relay chat on the daemon side. Relay clients are app-native (6.5). Existing ACP and control payloads are unchanged. |
| 7 | `docs/clients/native-app-state.md` *(new)* | Shared profile, generation-fencing, approval-reconcile, first-run-trust (D8) and quit/lifecycle contract for both apps. |
| 7 | `apps/linux/**` (including `src/{client,node,relaychat}/`), `apps/macos/**` (including `Sources/MetiqKit/`) *(new)* | Native apps, platform adapters, packaging metadata and tests per app. |
| 8 | `internal/daemonservice/**` *(new)*, `cmd/metiqd/service_windows.go` *(new)*, `cmd/metiq/daemon_cmd.go`, `scripts/systemd/metiqd.service`, `scripts/install.{sh,ps1}`, `internal/update/checker.go`, `cmd/metiq/admin_ops_cmd.go` | One service owner, separate manual process control, verified shared install and update generation. |
| 8 | `.github/workflows/{release,install-smoke}.yml`, `scripts/release/{assemble,sign-manifest}.sh` *(new)*, `docs/install/signed-releases.md` *(new)* | Artifact assembly, publish gates and trust docs. Add the named CI jobs from earlier phases to subsystem workflows, or to dedicated workflows where runner needs differ. |

Each new Go package gets colocated `*_test.go` files. Contract fixtures go under `docs/protocols/schema/gateway-v4/`, and app-native tests under each app's `tests/` or `Tests/` directory.

## 6. Risks and migration

- **Wire compatibility:**
  - v4 and the existing Nostr ACP/FIPS framing versions stay intact.
  - Test additive fields against older clients, including strict frame decoders.
  - Feature-gate relay chat and the FIPS gateway separately; unsupported servers leave those controls disabled.
  - Validate old/new FIPS sidecar combinations before changing the documented support floor.
- **Durable data:**
  - Profile/model IDs, usage projections and skill provenance are additive. Old records decode with absent or unknown fields.
  - No speculative backfill manufactures usage or trust.
  - Use the existing atomic store migration and revision practices.
  - Test rollback readers. If an old writer drops additive fields, keep a pre-upgrade backup and do not claim lossless mixed-version writes.
  - Never put opaque provider reasoning or credentials in that backup schema.
- **Install migration:**
  - Recognize legacy shell-installed binaries and units (`~/.config/systemd/user/metiqd.service`; `scripts/migrate-from-swarmstr.sh:154`) without treating arbitrary files as owned.
  - Back up or reconcile a recognized legacy unit only with explicit operator consent. Otherwise leave it and report the conflict.
  - Roll back app/binary generations independently of user data. If a later release has an irreversible schema migration, block binary rollback until a compatible backup is restored.
  - Keep Windows manual installation supported where a service identity is unsuitable.
- **Trust and scope:**
  - Client conformance (6.2), native consent, authenticated remote connection and daemon authorization are separate release gates.
  - A missing upstream endpoint, adapter capability, relay kind assignment, signing authority or platform entitlement is a concrete release blocker or a documented exclusion, never permission to ship a stub.
  - Do not claim generic "parity" where only a native equivalent has shipped.
- **Native client duplication** *(replaces the c-archive risk; D1 amended)*:
  - Two client implementations can drift in signing serialization, demultiplexing, reconnect and chat reduction.
  - Mitigation: the 6.2 schema, vectors, traces and live-daemon gate are release gates for each app, and v4 wire changes must update them in the same PR.
- **Upstream drift:** references keep moving. The Phase 0 `baseline.json` is the only comparison point. A later refresh is a new Beads issue, not an edit to this plan.

## 7. Implementation order

1. **Freeze references and restore measurement.**
   - Claim the Phase 0 Beads issues.
   - Land the raw-log removal (0.4) and the Windows build split (0.5) independently.
   - Then land the parser and its tests.
   - Then atomically regenerate the catalogs and publish the reviewed gap matrix.
2. **Land shared runtime and store contracts.**
   - Merge reasoning resolution before the provider adapters.
   - Merge the context budget before changing admission.
   - Wire memory notifications and the worker together, so removing the ticker cannot strand dirty work.
   - Land the containment/vault (Phase 4) and changed-NIP/FIPS (Phase 5) branches in parallel with the runtime work.
3. **Land compatible operator slices.**
   - Merge each gateway descriptor/schema/handler/test set atomically, then the UI and CLI projections.
   - Wire channel drafts only after the ordered turn output and the delivery-failure tests.
   - Merge typed local subagent integration before exposing new controls.
   - Enable outbound editor backends only after the policy and supervisor tests.
4. **Ship the local shared client and lifecycle foundations.**
   - Extract device auth, and land the persistent Go client with CLI compatibility.
   - Then land the 6.2 contract (schema, vectors and traces), and the native clients against it.
   - Land real service registration and the platform process handling independently.
   - Installers keep using the old production channel until signed artifacts are available.
5. **Add remote lanes and native clients.**
   - Enable authenticated FIPS WS after the mandatory v0.6 real-daemon test passes.
   - Ship relay chat only with registered kinds, encrypted conformance and durable duplicate-admission coverage.
   - Land GTK and Swift independently against the same contract.
   - Enable each node capability only after its consent, limits and invocation contract pass.
6. **Promote one signed release.**
   - Stage and test all six bundles plus the native desktop packages.
   - Land the canonical owner (D4), installer, updater, manifest and published artifact contract together.
   - Verify a new install, an upgrade and a rollback before promoting `latest`.
   - Close Beads issues on verified acceptance, and report remaining exclusions against the frozen baseline, not the August snapshot.

## 8. Dependency graph (phase level)

```
P0.1 ─┬─► P1.1 ─► P1.2 ;  P1.1 ─► P1.4, P1.5 ;  P0.1 ─► P1.3 ─► P1.6
      │          P1.3 ─► P2.4 ─► P2.5 ;  P1.3 ─► P4.4 ◄─ P3.1
      ├─► P1.7 ─► P1.8 ─► P1.10 ◄─ P0.3 ;  P0.1 ─► P1.9
      ├─► P0.2 ─► P0.3 ─► P2.1 ─► P2.3 ;  P0.3 ─► P2.2a ;  P6.1 ─► P2.2b
      │          P1.3 + P2.1 ─► P2.6 ─► P7.3 ─► P7.1/P7.2 (6.1 decodes the fields additively; no hard edge)
      ├─► P3.1 ─► P3.2 ;  P3.1 + P4.1 ─► P3.3 ─► P3.4
      ├─► P4.1, P4.2, P4.3, P4.5, P4.6
      ├─► P5.1 ─► P5.2 ;  P0.1 ─► P5.3
      │          P2.1 ─► P2.7 (first-run pairing) ─► P7.3 ;  P1.3 ─► P2.8 (empty replace)
      └─► P6.1 ─► P6.2 ◄─ P2.6 ;  P6.2 ─► P6.6-linux/-macos ─► P7.* ◄─ P4.1, P4.2, P8.1, D8
                 P5.1 + P4.2 ─► P6.4 ─► P6.5 (app-native relay clients)
P5.3 + P6.1 + P4.2 ─► P6.3
P0.5 ─► P8.1 ─► P7.* ─► P8.2 ─► P8.3 ◄─ DEC-OWNER ;  P8.3 + P7.1 + P7.2 ─► P8.4
P0.4, P0.5 have no dependencies.
```

## 9. Execution index (one Beads issue per row)

Row IDs match section numbers. Use the `ID` as the Beads issue title prefix, and create the `Depends on` edges as `bd` blocking deps. `DEC-OWNER` is a decision issue (Q1), not code.

Size: S ≤ 2 days, M ≤ 1 week, L ≤ 3 weeks, XL > 3 weeks (split further during claim).

| ID | Goal | Done when | Key files | Depends on | Size |
|---|---|---|---|---|---|
| 0.1 | Freeze reference baseline | `docs/parity/baseline.json` lists every reference URL, full SHA, date and blob hash; the Hermes archive hash is recorded or labelled unversioned | `docs/parity/baseline.json` | — | S |
| 0.2 | Revision-pinned paritygen with the moved CLI layout | `refresh-parity.sh --openclaw-rev <sha> --check` passes; scanner tests green | `cmd/paritygen/*`, `scripts/refresh-parity.sh` | 0.1 | M |
| 0.3 | Behavioural gap matrix | Each refreshed gap has a disposition backed by a test or a reason; the `registry.go` stub audit is done | `docs/parity/*` | 0.2 | M |
| 0.4 | Remove the Anthropic raw dump | No `/tmp` write; sentinel test green | `internal/agent/chat_anthropic.go` | — | S |
| 0.5 | Windows and darwin builds of both binaries | `CGO_ENABLED=0` windows and darwin (amd64 and arm64) builds of `metiq` and `metiqd` pass in CI | `cmd/metiq/daemon_process_*.go`, `ci.yml` | — | S |
| 1.1 | Reasoning policy and model mapping | `TestReasoningResolutionByModel`; no hard-coded `medium` | `internal/agent/reasoning_policy.go`, catalog, `bridge.go` | 0.1 | M |
| 1.2 | Opaque continuation replay | `TestToolRoundOpaqueReplay`, `TestFallbackDoesNotReplayExecutedTool` | `chat_anthropic.go`, `chat_openai_responses.go`, `agentic_loop.go` | 1.1 | M |
| 1.3 | Turn output append/replace contract | Exactly one terminal per run; fallback clears via `replace` | runtime sink, gateway `ChatStream` | 0.1 | M |
| 1.4 | Session pinning and auth profiles | Session stores profile and model IDs; key state is profile scoped | `session_runtime_metadata.go`, `keyring.go` | 1.1 | M |
| 1.5 | Provider routes | Each new route has a live opt-in test; no untested aliases | `provider_registry.go`, plugin providers | 1.1 | L |
| 1.6 | Usage ledger | `TestUsageLedgerDeduplicatesTerminalWrite`; `sessions.usage*` additive | usage projection, store | 1.3 | M |
| 1.7 | Unified ContextBudget compaction | `TestCompactionUsesAdmissionBudget`, `TestCompactionRevisionConflictKeepsHistory`; 100k constant removed | `internal/context/*`, `cmd/metiqd/main.go` | 0.1 | L |
| 1.8 | Event-driven memory maintenance | Ticker removed; `TestMemoryWakeupDuringCompaction`, `TestMemoryResumeSchedulesMissedDaily` | `memory_maintenance.go`, `maintenance_wakeup.go` | 1.7 | M |
| 1.9 | Session search and project-memory walk | `TestSessionSearchFiltersBeforeSnippets`, `TestBootstrapIncludeContainment`, incognito exclusion test | `toolbuiltin/session_search.go`, `bootstrap_files.go` | 0.1 | M |
| 1.10 | Memory feature delta review | Disposition per upstream memory feature; `planned` items have tests | `internal/memory/*`, `docs/parity/*` | 0.3, 1.8 | M |
| 2.1 | Gateway method families (excluding `update.hold`) | `TestAdvertisedMethodsDispatchWithScopes`, `TestPatchManyAtomicOnConflict`, `TestNodeScopeUpgradeWaitCancels` | `internal/gateway/methods/*`, `control_rpc_parity.go` | 0.3 | L |
| 2.2a | CLI commands and slash registry (non-streaming) | Golden help and live-handler tests; no stub aliases | `cmd/metiq/registry.go`, `interactive_cmd.go` | 0.3 | M |
| 2.2b | Streaming terminal chat, attach and resume | Interactive chat and attach run over `pkg/metiqclient` | `cmd/metiq/interactive_cmd.go` | 2.2a, 6.1 | M |
| 2.3 | Web UI operator views | Session-switch, reconnect and permission fixtures; no resolved secrets rendered | `internal/webui/src/js/*` | 2.1 | M |
| 2.4 | Channel reply streaming | `TestDraft*` suite green; manual threaded long reply | `draft_stream.go`, `channel_reply_stream.go` | 1.3 | M |
| 2.6 | Protocol v4 alignment | `TestChatErrorKindMapping`, `TestChatHistoryDeltaCursor`, `TestConnectToleratesUnknownAuthTokens`; protocol doc updated | `internal/gateway/protocol/*`, `docs/parity/protocol-v4-chat-streaming.md` | 1.3, 2.1 | M |
| 2.7 | First-run pairing server path (D8) | `hello-ok` delivers the device token; `device.pair.code` issues single-use 10-minute codes; strict `auth.bootstrapToken` redemption; `TestHelloOKDeliversDeviceToken`, `TestBootstrapTokenSingleUse` | `internal/gateway/protocol/frames.go`, `internal/gateway/ws/runtime.go`, `cmd/metiqd/main_pairing.go` | 2.1 | M |
| 2.8 | Empty `replace:true` delivery | Producer and coalescer deliver an empty replacement; regression tests for empty append, empty replace and replace-then-terminal | `internal/gateway/ws/{event_bus,runtime}.go`, `chat_stream_test.go` | 1.3 | S |
| 2.5 | Adapter conformance and upstream adapter review | Conformance per adapter; dispositions recorded for each upstream-only adapter | `internal/extensions/*` | 2.4 | L |
| 3.1 | Unified local subagent lifecycle | `TestSpawnUsesDurableAdmission`, `TestRestartReconcilesChildWithoutReplay`; orchestrator has a production caller | `orchestrator.go`, `agent_run_orchestrator.go` | 0.1 | M |
| 3.2 | Parent controls and `agents/*.md` | `TestSteeringChecksOwnerAndGeneration`; definitions cannot widen permissions | subagent pkg | 3.1 | M |
| 3.3 | Zed ACP server (`metiq acp serve`) | `TestEditorACPCancelDuringPermission`; manual Zed session | `internal/editoracp/*`, `cmd/metiq/acp_cmd.go` | 3.1, 4.1 (editor terminal capability executes locally) | L |
| 3.4 | Outbound ACP backends | `TestBackendTerminalOnProcessExit`; pinned Codex/Claude adapters pass conformance | `internal/acp/editorbackend/*` | 3.3, 4.1 | L |
| 4.1 | Seatbelt and bwrap drivers | `TestSandboxDriverFailsClosed`; real fs and egress tests on both OSes; `conformance.go` names only real drivers | `internal/sandbox/*`, `conformance.go` | 0.1 | L |
| 4.2 | Vault adapters (pure-Go Secret Service; stdin-fed darwin helper) | `TestLockedVaultDoesNotFallBack`; no `secret-tool` dependency; no secret in argv | `internal/secrets/keychain_*.go` | 0.1 | M |
| 4.3 | Untrusted-content provenance | Ingress provenance tests; E2E path confirmed | channel ingress, `audit.go` | 0.1 | M |
| 4.4 | Hook events with emitters | `TestHookObservesOnlyCommittedTransition`; unknown names produce a diagnostic | `hooks/claude.go`, `registry/hook_events.go` | 1.3, 3.1 | M |
| 4.5 | Skill restrictions and provenance | `TestSkillCannotWidenPermissions`; lockfile written | `internal/skills/*`, `installer/*` | 0.1 | M |
| 4.6 | MCP transports, callbacks and stdio server | `TestMCPCredentialsStayOnOrigin`, `TestMCPElicitationCancel`; `metiq mcp serve --stdio` | `internal/mcp/*`, `cmd/metiq/mcp_cmd.go` | 0.1 | L |
| 5.1 | Changed-NIP fixtures | A wire fixture per changed NIP passes | `internal/nostr/nipXX/*`, runtime | 0.1 | M |
| 5.2 | Unimplemented-NIP classification | Each NIP is implemented with a test, or excluded with a reason | `internal/nostr/*` | 5.1 | L |
| 5.3 | FIPS v0.6.0 sidecar | Two-node `fips-real-daemon` green on the v0.6.0 pin; no `nsec:` in fixtures | `fips-real-daemon.yml`, `fips_*.go`, fixtures | 0.1 | M |
| 6.1 | `pkg/metiqclient` | `TestV4HandshakeAndInterleavedEvents`, `TestDeviceV3SigningMatchesServer`, `TestReconnectDoesNotReplayMutation`; CLI uses it | `pkg/metiqclient/*`, `protocol/device_auth.go` | 0.1 | L |
| 6.2 | v4 client contract and conformance gate | Schema validated against server encoder output; v3 signing and FIPS derivation vectors and behaviour traces pass in Go; `client-conformance` CI runs the live-daemon gate | `docs/protocols/gateway-v4-client-contract.md`, `docs/protocols/schema/gateway-v4/**`, `internal/gateway/protocol/contract/*` | 6.1, 2.6 | L |
| 6.3 | Remote v4 over FIPS (npub-bound, no TLS pin) | `TestFIPSGatewayRejectsDerivationMismatch`, `TestFIPSPeerNpubGrantsNothing`; `remote-fips-v4` CI | `gateway_fips.go`, `fips_gateway_dial.go` | 5.3, 6.1, 4.2 | M |
| 6.4 | Relay chat v1, daemon side and spec | Spec frozen; kinds registered; `TestRemoteChat*` green | `internal/nostr/runtime/remote_chat.go`, `cmd/metiqd/remote_chat.go`, `docs/protocols/metiq-remote-chat-v1.md` | 5.1, 6.1, 4.2 | L |
| 6.5 | Relay chat v1, app-native clients | Linux (nostrc) client passes the EOSE/OK/CLOSED/AUTH/duplicate fixtures; macOS stack qualified, or documented as a v1 exclusion | `apps/linux/src/relaychat/*`, `apps/macos/Sources/MetiqKit/RelayChat/*` | 6.4, 4.2 | M |
| 6.6-linux | Native C v4 client (libsoup3, libsodium) | Passes the 6.2 vectors, traces and live gate on both arches | `apps/linux/src/client/*` | 6.2 | M |
| 6.6-macos | Swift v4 client (`MetiqKit`) | Passes the 6.2 vectors, traces and live gate on both arches | `apps/macos/Sources/MetiqKit/*` | 6.2 | M |
| 7.1 | GTK app | `linux-native` CI; manual checklist and HIG review | `apps/linux/**` | 6.6-linux, 4.1, 4.2, 8.1, 7.3 | XL |
| 7.2 | macOS app | `macos-native` CI; manual checklist | `apps/macos/**` | 6.6-macos, 4.1, 4.2, 8.1, 7.3 | XL |
| 7.3 | App state, profiles, first-run trust (D8) and lifecycle contract | Profile schema, generation fencing and approval reconcile specified and covered by 6.2 traces; `QuitDuringCaptureReportsCancelled`, `ApprovalsSurviveClientRestart` | shared spec in `docs/clients/native-app-state.md` (new), app stores | 6.2, 2.6, 2.7 | M |
| 7.4 | Native node runtime and capabilities | `TestNodeRejectsPendingPairing`, `TestNodeDuplicateInvokeDoesNotCaptureTwice`; artifact upload verified | `apps/*/node`, node section of the 6.2 contract | 6.6-linux, 6.6-macos, 4.1 | L |
| 7.5-linux | Identity UI: NIP-55L, NIP-46 and libsecret | Grotto approval flow and NIP-46 pairing verified | `apps/linux/src/identity.c` | 7.1, 4.2 | M |
| 7.5-macos | Identity UI: NIP-46 and Keychain | NIP-46 pairing and Keychain device key verified | `apps/macos/Sources/MetiqApp/IdentityStore.swift` | 7.2, 4.2 | M |
| 8.1 | Service owner (systemd, launchd, SCM) | `TestServiceInstallIdempotent`, `TestServicePathsWithSpaces`; `daemon install` is no longer a stub | `internal/daemonservice/*` | 0.5 | L |
| 8.2 | Release producer | Six signed CLI/daemon bundles, deb/rpm (`metiq`, `metiq-desktop` with static nostrc) and a notarized `.app`/DMG with embedded helpers, all from one tag | `release.yml`, `scripts/release/*` | 8.1, 0.5, 7.1, 7.2 | L |
| DEC-OWNER | Decide the release owner (Q1) | Owner recorded in the release-identity constant; signing authority verified | — | — | S |
| 8.3 | Signed manifest, trust and Sparkle appcast | `TestReleaseManifestBadSignature`; keys pinned; appcast EdDSA-signed | manifest tooling, installers | 8.2, DEC-OWNER | M |
| 8.4 | Installers, updater (with `update.hold`) and macOS self-install | `TestInstallRejectsUnsafeArchive`, `TestUpgradeRollbackKeepsConfig`, `TestDryRunNoSideEffects`; `installer-e2e` on six targets, including skew cases (D10) | `install.{sh,ps1}`, `update/checker.go`, `admin_ops_cmd.go` | 8.3, 7.1, 7.2 | L |

---


## Appendix A — Evidence (December 2026 audit)

### Prior art
- `docs/plans/parity-plan-2026-08-31.md` is complete (29/29 items checked).
  - Phases covered: security wiring, lifecycle durability, provenance, contract projection, and FIPS ops.
  - Its verdict still holds: Metiq is not a stale port. NIP coverage, the checkpoint DAG and Nostr ACP are ahead of upstream.
- `docs/plans/2026-07-24-parity-plan.md` and `agent-harness-optimization-2026-05-25.md` are older.
- Parity tooling:
  - `docs/parity/README.md:3-34` documents the snapshots and the refresh flow.
  - `scripts/refresh-parity.sh` drives the refresh.
  - The generator is `cmd/paritygen/main.go` (check mode at `:150-171`).
  - Snapshots: `docs/parity/{gateway-method-parity,cli-parity,gateway-triage,core-deviations,control-transport-deviations}.json`.

### Contract parity (gateway, CLI, web UI)
- **Snapshots are stale.** They record openclaw `c7cf49ec…` (2026-08-31). openclaw HEAD is 10,471 commits ahead.
- **The refresh tool is broken.** `OPENCLAW_ROOT=… scripts/refresh-parity.sh --check` fails with `paritygen: parse core CLI descriptors: marker "const coreCliCommandCatalog" not found`.
  - It still fails at `6462ce248`.
  - At that HEAD, `src/cli/command-catalog.ts` holds **policy entries only**, and `command-catalog-policies.ts` is gone (policy now lives in `command-{path,registration,startup}-policy.ts`).
  - Command **names** live in `src/cli/program/core-command-descriptors.ts` and `subcli-command-metadata.ts`, plus `command-group-descriptors.ts`.
  - Gateway descriptors are in `src/gateway/methods/core-descriptors.ts` and `core-descriptors.appended.ts`.
- **Delta refresh @`6462ce248`** (scout counts, regex-derived; Phase 0.3 re-derives them):
  - **Gateway descriptors.** 589 rows, versus 393 in the August snapshot. 233 rows are absent from `gateway-method-parity.json`.
    - **About 213 of those are absent from Metiq and not in the plan's list below.** Families include:
      - `chat.{inject,predict,steerNow,videoUpload,pendingInputs.*}`
      - `sessions.{steerActive,steerTarget,setInvolvement,files.*,storage.*,trajectoryArchive.*,catalog.{import,resolve,route},processes.*}`
      - `session.{reactions.*,publicShare.set,members.setAccess,members.revokeToolGrant}`
      - `cron.{history,bind,acknowledgeFailure}`
      - `models.auth*`, `mcp.{authLogin,authLogout,authStatus,events.list}`, `mcp.app.*`
      - `memory.{get,status,search.owner}`
      - `skills.library.*`, `templates.*`, `transcripts.*`
      - `update.runs.*`, `backup.*`, `gateway.{stop.request,suspend.handoff}`
      - `diagnostics.{capabilities,cpuProfile,heapProfile,heapSnapshot}`
      - `device.pair.code`, `exec.approvals.native.commit`
      - `computer.*`, `canvas.document.*`, `talk.*`, `environments.*`
      - `users.*` (~30), `themes.*`, `openclaw.setup.*`, `openclawId.*`, `push.web.*`, `presence.*`, `mentions.*`
    - **Removed upstream since August:** `tasks.{list,get,cancel,retry,dismiss}`, `sessions.recover`, `sessions.compaction.{list,restore,branch}` and the `doctor.memory.*` dreaming-repair methods. Metiq's implementations of these become `native-equivalent` or Metiq-only in triage, not parity requirements.
  - **CLI.** 72 top-level commands. In addition to the 17 below, Metiq lacks `chat`, `dashboard`, `devices`, `pairing`, `templates`, `terminal`, `tools`, `tui`, `uninstall`, `docs`, `id`, `pair`, `storage`, `worker`, `reset`, `promos`, `clawbot` and `crestodian`. Some of these may exist as sub-actions; verify.
  - **Control UI pages** not in the plan's first list: `approvals`, `question`, `devices`/`device`, `search`, `skill-workshop`, `templates`, `memory-import`, `model-setup`, `connection` and `access`. Likely divergences: `meetings`, `cloud-workers`, `lobsterdex`, `portals`, `dashboards`, `custodian`.
  - **Protocol v4.**
    - `packages/gateway-protocol/src/version.ts` sets `PROTOCOL_VERSION=4` and `MIN_CLIENT_PROTOCOL_VERSION=4`.
    - The chat events gained these fields:
      - `final.yielded`
      - `aborted.localModelMayStillBeFinishing` and `aborted.errorMessage`
      - `error.errorKind` ∈ {refusal, timeout, rate_limit, context_length, state_contention, unknown}
      - `status.phase` retry info (`attempt`, `maxAttempts`, `reason`, `retryAt`)
    - `chat.history` has a delta mode (`kind:"delta"`, `deltaCursor`, `knownState`, `pendingInputs`, `inFlightRun`, `activity`), absent in Metiq.
    - `ConnectParams.auth` gained `bootstrapToken`, `approvalRuntimeToken` and `agentRuntimeIdentityToken`. The device payload is still `v3|…`.
- **Gateway methods** (against the August snapshot): 393 upstream methods; 334 implemented, 37 missing.
  - Important missing methods include:
    - `sessions.patchMany` and `sessions.move`
    - `sessions.companion.*`
    - `sessions.catalog.startTerminal`
    - `session.members.listEvidence`
    - `device.scopes.requestUpgrade/waitUpgrade`
    - `diagnostics.lanes`
    - `plugins.inspect`
    - `update.hold`
    - `tools.github.*`
    - `desktop.observe/launch`
    - `projects.*`
- **CLI:** 70 upstream commands; 39 implemented, 14 deviations, 17 missing (`agent`, `audit`, `telemetry`, `infer`, `capability`, `users`, `connect`, `worktrees`, `attach`, `resume`, `dns`, `proxy`, `webhooks`, `directory`, …).
  - `cmd/metiq/registry.go:101` registers several of these names, so they may be stubs. Verify.
  - There is no TUI and no session `resume`/`attach`.
  - Codex-style slash commands are missing: `/resume`, `/fork`, `/compact`, `/model`, `/permissions`, `/status`, `/usage`, `/diff`, `/review`, ….
- **Web UI:** `internal/webui/src/js/views.js` has no logs/activity/debug, model-providers, secrets, plugins, worktrees or canvas views.

### Agent runtime (`internal/agent`)
- **Thinking and reasoning.**
  - `thinking_level` (`internal/config/file.go:880`) collapses into an integer budget (`cmd/metiqd/main.go:5011`).
  - Anthropic uses a fixed budget (`chat_anthropic.go:180,279`).
  - OpenAI Responses hardcodes `effort:"medium"` (`chat_openai_responses.go:148`).
  - Chat Completions and Gemini have no reasoning mapping.
- **Replay across tool turns.**
  - No Anthropic thinking `signature` or `redacted_thinking` replay (streaming deltas only at `chat_anthropic.go:317-332`; blocks skipped at `:503`).
  - No Responses `encrypted_content` or reasoning-item replay.
- **Accounting and auth.**
  - No session cost ledger; usage is per turn only (`runtime.go:165`, `provider_stream.go:87`). Pricing is a single in/out rate (`provider_registry.go:325-327`).
  - No auth profiles or per-session model/profile pinning.
  - No ChatGPT/Codex OAuth provider (only Copilot `oauth.go:56` and Anthropic `anthropic_oauth.go`).
- **Providers.** Missing relative to openclaw: llama-cpp, vllm, sglang, litellm, huggingface, nvidia, venice, cloudflare-ai-gateway, microsoft-foundry, bedrock-mantle, ….
  - *Correction:* `deepinfra` already exists in Metiq (`mkOpenAICompat("deepinfra"…)`, `provider_registry.go`).
  - *Delta @`6462ce248`:* likely provider extensions, inferred from directory names: `alibaba`, `arcee`, `baseten`, `byteplus`, `volcengine`, `chutes`, `featherless`, `gmi`, `kilocode`, `kimi-coding`, `liquid-ai`, `longcat`, `novita`, `opencode`, `qianfan`, `requesty`, `stepfun`, `synthetic`, `tencent` and `xiaomi`.
  - Routers: `bifrost`, `clawrouter`, `copilot-proxy`.
  - Local runtimes: `apple-fm`, `omlx`, `onnx`.
- **Plugin provider bridge.** Passes only `ThinkingBudget` and cache flags (`internal/plugins/providers/bridge.go:285`).
- **Strong areas:** SSE streaming (`provider_stream_sse.go`, `provider_stream_responses.go`), parallel tools (`agentic_loop.go:985-1084`), tool repair (`toolrepair/promote.go`), and failover (`fallback.go`).

### Memory and context
- **Compaction trigger and planner disagree.**
  - The trigger (`cmd/metiqd/main.go:4804`) assumes `maxCtxTokens := 100_000`, fires at 0.80 of that, and applies no output reserve or safety margin.
  - The planner (`internal/context/compaction_planner.go:75`, `session_memory_compact.go:62`) assumes 128k and a 1.2 margin.
  - The estimator is `len/4` (`token_budget.go:8`), with no provider-usage calibration.
- **Compaction timing.** Conversation compaction is synchronous in the turn. Memory-store compaction is a ticker (`cmd/metiqd/memory_maintenance.go:28`), which violates the timer-as-handler guardrail. An event trigger already exists in `ShouldCompactMemory`.
- **Missing capabilities.**
  - No agent-facing cross-session search tool (reference: hermes `tools/session_search_tool.py`).
  - Project memory loads only `BOOTSTRAP, SOUL, IDENTITY, USER, AGENTS` from one directory (`internal/agent/bootstrap_files.go:35`). There is no ancestor walk, `CLAUDE.md`, or `@include`.
- **Strong areas:** hybrid FTS/vector/MMR, extraction, dreaming (off by default), and provenance.

### Multi-agent
- **No editor-facing Agent Client Protocol (Zed ACP, stdio JSON-RPC)** in either direction. References: openclaw `src/acp/{server,translator,client}.ts`; hermes `acp_adapter/server.py:675-875`.
- **Backend runtime unimplemented.** `internal/acp/backend.go:143` `BackendRuntime` has no implementation, so Metiq cannot drive codex or claude-code agents.
- **Typed orchestrator is dead code.** `internal/agent/subagent/orchestrator.go:240` provides budgets, depth, an event stream and cancel, but nothing outside its tests calls `NewOrchestrator`.
- **Live spawn path is thin.** The live path is `session_spawn` (`cmd/metiqd/main.go:3575`, `agent_run_orchestrator.go:162`). It has no steer, send_input, resume or list_agents (reference: codex `multi_agents`), and no file-defined agents (`agents/*.md`).
- **Orphaned classification.** The `agent_spawn` permission classification (`permissions/classification.go:417`) has no matching tool.
- **Nostr ACP is ahead of the references.** It uses `acp_delegate` and pipelines. `internal/acp` uses the name "ACP" for a different protocol than Zed's.

### FIPS v0.6.0 delta
- **How Metiq talks to FIPS.**
  - Control socket client: `internal/nostr/runtime/fips_control_client.go` (build tag `experimental_fips`). Requests at `:505-525`; default paths at `:560-575`.
  - Data plane: JSON over TCP to `fd00::/8` on port 1337 (`fips_transport.go:3-11,63`; `fips_listener.go:57`).
  - Metiq uses neither the native API nor its own generated config.
  - Wiring: `cmd/metiqd/fips_daemon_runtime.go:20-55`.
  - Transport selection: `cmd/metiqd/acp_routing.go:495-545`.
  - `TransportSelector`: `transport_selector.go:134-325`.
- **Gaps.**
  1. The CI pin is v0.5.0-era (`.github/workflows/fips-real-daemon.yml:20-21`, `80f8f965…`, dated 2026-08-30). Docker copies binaries from `target/release` (`:90-95`), so verify the v0.6 crate-split paths.
  2. Both fixture configs set `nsec:` (`testing/fips/real-daemon/configs/node-{a,b}.yaml:3`). v0.6 refuses that at start; migrate to `fips.key` with `persistent: true`.
  3. `FIPSStatusSummary` still expects `tun_state`, `tun_name` and `effective_ipv6_mtu` on `control.sock` (`fips_control_client.go:107-109`). v0.6 moved them to `control-ipv6tun.sock`.
  4. v0.6 restricts control-socket ownership to root, the same user, or the `fips` group. The default-path logic does not account for that.
  5. No tests for the advert-signature check or the `configured_only` traversal default.
  6. Sleep-polling tests: `fips_integration_test.go:129-140,652-660`.
  7. Holepunch uses a hardcoded 30s answer timeout (`holepunch/manager.go:157`).
- **App framing unchanged.** `FIPSApplicationProtocolVersion = 1` (`fips_transport.go:33`) and `FIPSOverlayAdvertVersion = 1` (`fips_advert.go:19`) are Metiq's own framing and are unaffected.
- **References:** `/Users/bizarro/Documents/Dev/fips/RELEASE-NOTES.md`, `docs/how-to/upgrade-a-node-to-v0.6.md`.

### NIP delta (upstream since 2026-08-01)
- **Changed specs to re-verify:**
  - NIP-01: CLOSED/OK parameter (`98b57cf`); empty-filter/limit-0 clarifications.
  - NIP-22: kind 1111 replies to kind 1 (`13664fb`).
  - NIP-42: auth timing (`7b2b463`).
  - NIP-51: mute sets, relocated favourite follow sets, slash-command list (`7a2521b`, `6631b3e`, `400d157`).
  - NIP-78: kind 30078 requires AUTH (`6aeea60`).
  - NIP-86: new unallow/unban/claim methods (`5b99209`, `182a13e`, `62d5fed`).
  - NIP-92: imeta on kind 0 (`a79e21d`).
  - NIP-A3: payto (`dabfcb2…`).
  - NIP-CD: slash commands, new (`7b5ea85`, `400d157`).
- **Agent-relevant NIPs with no Metiq implementation found:** 09, 10, 18, 25, 29 (groups), 47 (NWC; a lightning `nwc.go` exists, so verify), 68, 69, 71, 72, B7 (Blossom; `internal/blossom` exists, so verify), C7, EE (MLS), CD, A3.
- **Implemented:** 05, 11, 17, 22, 23, 42, 46, 51, 57, 59, 60/61, 65, 70, 77, 86, 89/90 (DVM), 94, 96, 98, plus `internal/nostr/nip{13,34,37,38,43,58,62,66,67,87}`.

### Channels
- **Contract.** Metiq: `sdk.ChannelHandle` and optional handle interfaces (`internal/plugins/sdk/api.go:590-690,785`). openclaw: `ChannelPlugin` (`src/channels/plugins/types.plugin.ts:48`, `types.core.ts:244`), which adds directory, resolver, status, doctor, approvalCapability, security, heartbeat, agentTools, polls, unsend, effects and nativeCommands.
- **Streaming edits are unwired.** `NewDraftStreamController` (`internal/gateway/channels/draft_stream.go`) has no non-test callers.
- **Per-channel gaps:**
  - Typing: missing on email, iMessage, BlueBubbles, Google Chat, Mattermost, Feishu, IRC, SMS, Twitch.
  - Media: missing or thin on MS Teams (`attachments.go` is 37 lines), Google Chat, Email and WhatsApp Web.
  - Native commands: Discord and Slack only; no Telegram `setMyCommands`.
  - Signal: no threads or replies.
  - Discord: voice `SendAudio` is a stub.
- **Channels present upstream but missing in Metiq:** openclaw `voice-call`, `zoom-meetings`, `teams-meetings`, `slack-huddles`, `facetime`, `x`, `tlon`; hermes `ntfy`, `simplex`, `a2a`, `webhook`, `api_server`.

### Security, sandbox and secrets
- **Sandbox backends.** `internal/sandbox/backend_registry.go` registers docker (default `:38`), nop (requires `allow_unsafe_nop`, `:47-52`) and ssh.
  - No seatbelt (macOS) and no bwrap/landlock/seccomp (Linux). References: codex `codex-rs/sandboxing/src/{seatbelt.rs,bwrap.rs}`, `*.sbpl`, `codex-rs/linux-sandbox`.
  - `internal/policy/conformance.go:121` recommends a seatbelt driver that does not exist.
- **Secrets.** The keychain backends shell out (`internal/secrets/keychain_darwin.go` calls `security`; `keychain_linux.go` calls `secret-tool`, which is often absent).
- **Unverified.** No prompt-injection or external-content defence was found (reference: openclaw `src/security/external-content.ts`). Channel NIP-44 E2E (`audit.go:436`) needs confirmation.
- **Strong areas:** exec policy layering (`internal/permissions/exec_policy.go`) and audit (`internal/security/audit.go`, ~25 checks).

### Extensibility (plugins, skills, hooks, MCP)
- **MCP.**
  - No server mode: `cmd/metiq/mcp_cmd.go` only lists servers.
  - No elicitation or sampling in `internal/mcp`.
  - `sse` and `http` both map to the streamable transport (`manager_connection.go:186-226`).
- **Hooks.** The Claude-format hook mapping covers only 5 events (`internal/plugins/hooks/claude.go:37`). Missing: SessionEnd, SubagentStart/Stop, PreCompact/PostCompact, PermissionRequest/Denied, Notification, PostToolUseFailure, StopFailure, InstructionsLoaded, ConfigChange, CwdChanged, FileChanged, WorktreeCreate/Remove, TaskCreated/Completed, Elicitation/Result. Metiq has no native permission-request, file-change, cwd-change or notification hook.
- **Registry and skills.**
  - One registry source (ClawHub, `installer/clawhub.go`). No marketplace format and no provenance (references: hermes 4 hub sources, `plugins_provenance.py`; claude-code `.claude-plugin/marketplace.json`).
  - Skills lack `allowed-tools` and `paths:` frontmatter and a security scanner or lockfile (`internal/skills/skills.go`).

### Client protocol surface for the native apps
- **Gateway protocol v4.**
  - Version: `internal/gateway/protocol/version.go:9-10`.
  - Frames `req`/`res`/`event`: `frames.go:12-14`.
- **Handshake** (`internal/gateway/ws/runtime.go:~464-720`):
  1. Server sends `connect.challenge{nonce,ts}`.
  2. Client sends `connect` with `ConnectParams` (client, caps, commands, role, scopes, device{id, publicKey, signature, signedAt, nonce}, auth).
  3. Server replies `hello-ok` (features.methods/events/methodDescriptors, snapshot, auth.deviceToken, policy).
- **Auth.**
  - Order: trusted proxy, then shared token, then paired device token (`evaluateAuth` ~970-1030).
  - Device identity: Ed25519, payload v3 `v3|deviceId|clientId|mode|role|scopes|signedAt|token|nonce|platform|deviceFamily` (`ws/device_auth.go:43-57`).
  - NIP-98 on the upgrade request (`controlPrincipal` ~1040-1075, `internal/policy/control.go:28`).
- **Methods and events a native client needs.**
  - Scopes: `operator.read/write/admin/approvals/questions/pairing` and `node` (`frames.go:55-63`).
  - Chat stream: `events.subscribe`; the `chat` event is a union {status, delta, final, aborted, error} keyed by `(sessionKey, runId, seq)` (`docs/parity/protocol-v4-chat-streaming.md:3-28`; `chat.chunk` is not advertised).
  - Chat methods: `chat.send/history/abort`.
  - Sessions: `sessions.list/get/create/patch/delete/search/fork`, `sessions.subscribe`, `sessions.messages.subscribe`.
  - Approvals: `exec.approval.list/resolve`, `exec.approval.requested/resolved`.
  - Config and channels: `config.*`, `channels.*`.
  - Reference long-lived client: `internal/webui/src/js/gateway-client.js:200-235`.
- **Node role.**
  - Connect with `role:"node"`, caps and commands, and a mandatory device identity.
  - Command reconcile: `internal/gateway/nodeconnect/reconcile.go:104`.
  - Pairing: `node.pair.*`, `device.pair.*`.
  - Invocation: `node.invoke` triggers `node.invoke.request` to the node; the node replies with `node.invoke.progress` and `node.invoke.result` (`methods/schema_nodes.go:94`, `cmd/metiqd/control_rpc_nodes.go:~405-450`).
  - Offline queue: `node.pending.*` (`internal/gateway/nodepending/store.go`).
  - No Go node client exists. Only `internal/nodeclient/pending_surface.go` is present.
- **Remote over Nostr.**
  - Control RPC uses JSON-RPC in kind `events.KindContextVM` (`cascadia.CAS_INTENT`, `internal/nostr/events/kinds.go:78`) with signed **plaintext** content (`control_bus.go:~330-340,546`).
  - It is request/response only: no `events.subscribe`, no chat streaming, and no `secrets.store.*` (WS-only, `cmd/metiq/gateway_ws_client.go:60-62`).
  - Client: `cmd/metiq/cli_admin.go:129,310`.
- **No reusable public client package.**
  - No cgo anywhere.
  - `cmd/metiq/gateway_ws_client.go:63-96` is a one-shot `package main` client.
  - Protocol types are under `internal/`, so they are importable only inside the module; a c-archive needs `package main` with `//export`.
- **Daemon lifecycle.**
  - `metiq daemon install|uninstall` is a stub (`cmd/metiq/daemon_cmd.go:277-310`, returns "automatic service registration is not implemented").
  - No launchd plist in the repo.
  - `cmd/metiqd/main.go:618,7266` assume a supervisor.

### Native reference: openclaw macOS app (`upstream/main` a06612710e6; deltas at `6462ce248` noted in 7.2/7.4/D8)
- **App shell.** Swift 6.3, macOS 15, `LSUIElement` menubar app with an AppKit status item (`apps/macos/Sources/OpenClaw/MenuBar.swift`, `StatusMenuController.swift`).
  - Dependencies: Sparkle 2.10, swift-log, swift-subprocess, KeyboardShortcuts, Peekaboo, GRDB.
- **Gateway client.** Pure Swift, no FFI: `apps/shared/OpenClawKit/.../GatewayChannel.swift` over `URLSessionWebSocketTask`.
  - Protocol models are generated at build time by a SwiftPM plugin (`Plugins/GenerateGatewayProtocol/plugin.swift`, which runs `scripts/prepare-native-protocol.mjs --language swift`).
  - Discovery: Bonjour `_openclaw-gw._tcp` (`BonjourTypes.swift`), wide-area DNS-SD, Tailscale.
  - Identity: Ed25519 via CryptoKit in SQLite (`DeviceIdentitySQLiteStore.swift`).
- **Node capabilities.** `NodeMode/MacNodeModeCoordinator.swift`, `MacNodeRuntime.swift`.
  - Commands: `canvas.*` (WKWebView with a custom scheme), `screen.snapshot/record` (ScreenCaptureKit), `camera.list/snap/clip`, `location.get`, `system.notify`, `computer.act` (Peekaboo).
  - Voice Wake: Speech framework plus `swabble`. Talk mode: ElevenLabs/MLX.
  - Native `system.run` with exec approvals (`ExecApprovalsSocketServer.swift`).
- **Gateway lifecycle.** A LaunchAgent `ai.openclaw.gateway` (`GatewayLaunchAgentManager.swift`, `Launchctl.swift`) and a CLI installer (`CLIInstaller.swift`).
- **Chat.** Native SwiftUI (`OpenClawChatUI`: `ChatTransport.swift`, `ChatViewModel*.swift`), plus an embedded web dashboard (`Dashboard*.swift`).
- **Packaging.** `scripts/{package-mac-app,codesign-mac-app,notarize-mac-artifact,create-dmg,make_appcast}.sh`. Entitlements are generated inside `codesign-mac-app.sh`.
- **Tests.** Swift Testing (`apps/macos/Tests/OpenClawIPCTests`, 279 files).
- **Other references.**
  - openclaw `apps/linux` is a Tauri v2 shell (Bonjour discovery, tray, embedded Control UI). The user rejected that shape for Metiq.
  - hermes `apps/desktop` is Electron. hermes `apps/bootstrap-installer` is a Tauri installer that drives `install.ps1`.

### Native reference: nostrc GTK stack (`/Users/bizarro/Documents/Projects/nostrc`, `f6b9e0995`)
- **Build.**
  - CMake top level (`CMakeLists.txt`, 3.22, C11), with secondary Meson builds that consume the CMake tree (`apps/grotto/meson.build:44-52`).
  - Vala is reachable via generated VAPIs (`nostr-gtk/meson.build:315`, `nostr-gobject/meson.build:449`).
  - Apps are C with Blueprint `.blp` UI files and committed `.ui` fallbacks (`gnome/groundhog/CMakeLists.txt:48-106`).
  - Minimum versions: GTK ≥4.14, libadwaita ≥1.5, GLib ≥2.80.
- **NIP-55L signer.**
  - D-Bus name `org.nostr.Signer`, path `/org/nostr/signer` (`nips/nip55l/dbus/org.nostr.Signer.xml`, names in `nips/nip55l/include/nip55l_dbus_names.h:5-6`).
  - Methods: `GetPublicKey`, `SignEvent(eventJson, identity, app_id)`, `NIP44Encrypt/Decrypt(+ForApp, +B64)`, `CallWithContext`, `EnableTypedApprovalErrors`.
  - Signals: `ApprovalRequested/Completed`, `IdentitiesChanged`.
  - Typed errors `org.nostr.Signer.Error.*`; caller identity comes from the bus connection.
  - Implemented by `grotto-daemon` (`apps/grotto/daemon/packaging/systemd/user/grotto-daemon.service`).
  - Client example: `gnome/groundhog/src/identity/gh-signer-nip55l.c` (GTask with `g_dbus_connection_call`; app id `org.nostr.Groundhog`).
- **Groundhog patterns to reuse.**
  - Application and window: `AdwApplication` (`src/main.c:367`); `AdwNavigationSplitView` sidebar/content (`src/app/gh-window.c`).
  - Message list: hand-written `GListModel` stores (`gh-conversation-store.c:43-71`) feeding a `GtkListView` (`gh-conversation-view.c:747`).
  - Agent events: Groundhog already renders kinds 1200/1201/1202 (`src/app/gh-agent-event.h:8-10`, `gh-agent-event-row.c`).
  - Tray: StatusNotifierItem helper (`gnome/common/gn-status-notifier.[ch]`, `src/app/gh-tray.c`).
  - Notifications: `GNotification` (`src/app/gh-notifier.c:541-663`).
  - Background: portal plus autostart (`src/app/gh-background.c`).
  - Secrets: libsecret (`src/store/gh-store-key.c:166-174`), with a Keychain variant.
  - Packaging: Flatpak `gnome/groundhog/packaging/flatpak/org.nostr.Groundhog.yml` (GNOME 51 runtime, talks to `org.nostr.Signer` and `org.freedesktop.secrets`).
- **Libraries (pkg-config):** `libnostr`, `nostr_json`, `nostr-gobject-1.0` (GNostrRelay, pool, NIP-46 client), `nostr-gtk-1.0` (timeline, composer, markdown).

### Installer and release
- **`scripts/install.sh`.**
  - Platforms: Linux/Darwin on amd64/arm64/armv7 (`:56-70`).
  - Fetches one raw `metiqd-${GOOS}-${GOARCH}` (`:105`) from `metiq/metiq` (`:31`). No checksum or signature check; the `metiq` CLI is not installed.
  - Service: systemd user unit only (`:191-248`). No linger; `$(dirname "$0")` breaks under `curl|bash` (`:194`).
  - No onboarding hand-off (`:266-269`) and no uninstall.
- **`scripts/install.ps1`** fetches `metiqd-windows-*.exe`.
- **Release producer: none.** No goreleaser, no workflow publishing binaries, no signing or notarization, no deb/rpm/brew/flatpak/winget.
  - `ci.yml:75-84` builds to `/dev/null`.
  - `docker-release.yml` publishes images only.
- **Repo identity is inconsistent:** `metiq/metiq` (`install.sh:31`), `metiq-org/metiq` (`internal/update/checker.go:17`), `your-org` in docs.
- **Update path.** `metiq update` only prints a curl hint (`cmd/metiq/admin_ops_cmd.go:40-65`).
- **Smoke tests.** `.github/workflows/install-smoke.yml` runs a dry run on linux/amd64 only.
- **References.**
  - openclaw `scripts/install.sh` (3618 lines): `--proto '=https' --tlsv1.2`, sha256-verified downloads, `--no-onboard`/`--verify`, `doctor --fix` on upgrade, plus `install.ps1` and release workflows for mac/linux/windows.
  - hermes `scripts/install.sh`: staged manifest, pinned `uv` verified against `pm/lock.json`, `gateway install --start-on-login`.

## Open Questions (remaining)
The four scaffold questions are resolved in §3 (D1–D4). These remain open:
- **Q1 — Release owner.** Publish signed releases from `chebizarro/swarmstr`, the actual remote, or create and verify a `metiq` GitHub organization first? D4 defaults to `chebizarro/swarmstr`. This blocks 8.3.
- **Resolved during critique:**
  - Q2, relay-chat kinds: new cascadia-nips kinds (6.4).
  - FIPS end-to-end encryption: yes, so no TLS pin (6.3).
  - App-first install: D10.
  - First-run trust: D8.
  - Darwin vault: D9.
  - Relay-chat client owner: app-native per platform (6.5). D1 was amended 2026-12-18, so there is no Go in the desktop apps.
  - Each of these is a recommended default and can be revisited before its Beads issue is claimed.

## References
- Reference checkouts:
  - openclaw `/Users/bizarro/Documents/Dev/openclaw` (`openclaw/openclaw` `6462ce248`, shallow; first audit at a06612710e6)
  - codex `/Users/bizarro/Documents/Dev/codex` (3acc7769ec5)
  - claude-code `/Users/bizarro/Documents/Dev/claude-code` (dc2e70d; plugins, docs and changelog only, no runtime source)
  - hermes `/Users/bizarro/Documents/Dev/hermes-agent-main`
  - nips `5478be7` (upstream through `6de9d24`, plus the local NIP-BRO-01 commit)
  - fips v0.6.0
  - nostrc
- `docs/plans/parity-plan-2026-08-31.md`, `docs/parity/README.md`, `docs/parity/protocol-v4-chat-streaming.md`, `docs/protocols/nostr-event-driven-guide.md`.
- FIPS: `RELEASE-NOTES.md`, `docs/how-to/upgrade-a-node-to-v0.6.md`, `docs/how-to/migrate-an-embedder-to-v0.6.md`.
- Native client core decision: `docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md` (Go c-archive costs, nostrc inventory, Groundhog precedent, Swift Nostr options).
