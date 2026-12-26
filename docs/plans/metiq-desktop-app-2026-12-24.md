# Metiq Desktop App (full harness UI): Plan

## Goal

Turn the two thin native operator clients (`apps/linux`, GTK4/libadwaita in C; `apps/macos`, SwiftUI/AppKit in Swift 6) into the full user interface for the metiq agent harness, and add a native Windows app. The apps must cover graphical install and onboarding, configuration of providers, models, channels, DM policy, plugins, skills, MCP, agents and cron, a rich chat and task-planning workspace, multi-tenant use, and deep OS integration (menu bar / tray indicators and menus, notifications, autostart, offline storage). A ninth phase adds voice and talk, an embedded terminal, worktree and Git review, Canvas and contributed web content, and a memory browser and editor. The UX bar is the OpenClaw Control UI plus its macOS app, and the Hermes desktop app.

## User decisions (2026-12-24)

| Topic | Decision |
|---|---|
| UI architecture | Fully native on each platform, with no shared Go or Rust core. The window shell, navigation and every primary surface use the platform toolkit. |
| Web views *(revised)* | An embedded web view is allowed as a component for content that is web by nature. For anything else it is one option to weigh against a native implementation, never the default, and never the primary UI toolkit. This replaces the first draft's "no web view" rule. See DD8. |
| Component sourcing *(added)* | Before implementing any component, investigate existing platform controls and maintained native widget libraries thoroughly, and record the evaluation. When the only choices are a web view or a substandard or deprecated widget, weigh extraction from a working application, reimplementation and a new implementation against them. See DD8. |
| New components *(added)* | A newly written, reimplemented or extracted component goes upstream into nostrc (`nostr-gtk`, `nostr-gobject`) or into a self-contained package that can be offered to the upstream toolkit. It is never buried in the app. See DD8. |
| Nostr libraries *(revised)* | nostrc on Linux, including its GTK widgets, rather than a reimplementation. A qualified platform-native library on macOS and Windows. See DD1, W5.7 and W5.8. |
| Scope *(added)* | Voice and talk with wake word on every platform, an embedded terminal, worktree and Git review, Canvas, board frames and MCP app views, and memory browsing and editing are in scope as phase 9. A memory graph on a richer memory model is phase 10. A Windows signer and relay-chat adapter is in phase 5. See DD9. |
| Windows terminal *(added)* | No web view fallback. The Windows terminal waits for a native control. |
| Store encryption *(added)* | Whole-file encryption with a bundled SQLCipher on all three platforms. See DD4. |
| First release *(added)* | The first signed release does not wait for phases 9 and 10. |
| Tenancy | All three layers are surfaced: paired daemons, user profiles with roles inside a daemon, and agents inside a daemon. |
| Daemon lifecycle | The app installs, onboards and supervises a local `metiqd`, and can also pair with remote daemons. |
| Platforms | macOS, Linux and a new Windows app. |
| Offline | Offline-first: local store plus an outbox, so messages and edits can be composed offline and reconciled on reconnect. |

Rows marked *revised* or *added* come from the review round that followed the first draft. §9 records what changed.

## How to use this plan

- Beads (`bd`) is the only issue tracker and the status authority. Each row of the execution index (§7) is one Beads issue under epic `swarmstr-5v4ua`, with the row ID at the start of its title; this document carries no status.
- Decisions in this plan are numbered **DD1–DD9**. Decisions of `docs/plans/metiq-parity-native-2026-12-17.md` are cited as **Dec-D1 … Dec-D10**.
- Work items are **W1.1 … W10.2**, grouped into ten phases. Each phase ends with a gate-closure row (**W1.G … W10.G**) that owns the full text of its gate **G1 … G10** from §6, so no gate item is left without an issue.
- Every row that builds UI records a DD8 component evaluation in its issue. That is part of "Done when" for each such row and is not repeated in the index.
- New names proposed here (methods, events, files, types) are marked as new where they first appear. Everything else exists today.
- A section called "Changes from the planning export" (§9) records where this plan deliberately differs from the generated draft, and why.

## 1. Summary

Refactor the Linux and macOS app layers into native, capability-gated workspaces and add a Windows App SDK / WinUI 3 client in C#. Keep the existing v4 transports, daemon services and daemon-owned execution paths. The three apps share contracts, fixtures and a feature matrix, not runtime code.

The work delivers graphical install and onboarding, local and remote daemon management, native settings and planning, and encrypted offline history with a durable outbox for text sends plus pending edits for configuration and tasks.

A paired daemon is the isolation boundary in this release. User profiles and roles govern access inside that daemon, and agents route work; neither is presented as an isolated tenant. A feature ships only after its daemon behaviour and all three native clients pass the corresponding gate.

Daemon work comes first. Four groups of additive gateway changes unblock the clients: a private setup handoff with live provider verification, a typed and secret-safe configuration surface, task editing with opt-in role ceilings, and a receipted local-turn admission path that makes queued sends safe.

Phase 9 adds voice and talk over the daemon's audio relay, an embedded terminal, worktree and Git review, Canvas and contributed web content (board frames and MCP app views), and a memory browser and editor. These need a fifth group of daemon changes: a byte-preserving terminal stream, declared talk audio formats, read-only worktree status and diff, and memory browse and write. Phase 10 adds a memory graph editor on a richer memory model, which gets a daemon plan of its own. Neither phase holds up the first signed release.

Three standing rules apply to every UI row (DD8).
- Use an existing platform control or a maintained native library first, and record the investigation.
- When the only choices are a web view or a substandard widget, weigh extraction, reimplementation and a new implementation against them. Whatever is built goes into nostrc or into a self-contained package that can be offered upstream.
- An embedded web view may render content that is HTML by nature, inside an isolated component. It is never the shell or a substitute for a native page.

## 2. Current-state analysis

### 2.1 Boundaries and what changes

| Boundary | Current path and ownership | What changes |
|---|---|---|
| Linux app | `Desktop` in `apps/linux/src/app/main.c:17-42` owns widgets, the selected profile and a `GtkStringList`. `AppController` in `controller.c:20-45` owns one `MetiqClient`, the subscription, selected session, read slots and preview. `available` drains pushes on the owning `GMainContext`; `AppChange` drives widget rendering (`controller.c:411-493`). `Ticket` and `AppFence` guard callbacks and drain on Quit. | Split application, window and daemon-context ownership. Keep the installed client ABI and the controller's injectable RPC seam. Stop rebuilding the entire chat box and session list on each refresh. |
| macOS app | `AppDelegate` constructs `DaemonProfiles` and one `@MainActor @Observable AppStore` (`Sources/MetiqApp/AppStore.swift:15-71`). `AppStore.run` owns one subscribed connection and uses route, owner, generation and selection checks. `GatewayConnection` is an actor with a single reader, serialized writes, bounded waiters and one buffered subscription. `NativeProfileStore` and `KeychainDeviceVault` are separate actors. | Keep those ownership boundaries. Move connection and reconciliation state into per-daemon contexts, and navigation into window-owned state. |
| Windows | The Go CLI and daemon cross-build and are PE-checked on Linux; there is no native GUI and no native Windows CI lane. `internal/daemonservice/scm_windows.go:88-140` requires elevation for mutations, a dedicated service identity and provisioned state paths. | Add a native client, a packaged GUI, native CI, and a non-elevated local daemon option. Leave SCM available to administrators. |
| Gateway and chat | `ws.Runtime` authenticates `connect`, reports the effective grant in `hello-ok`, and checks method descriptors before dispatch. **Desktop composers call `agent`, not `chat.send`** (`apps/linux/src/app/controller.c:678`, `apps/macos/Sources/MetiqApp/AppStore.swift:344-346`; handler at `cmd/metiqd/control_rpc_agents.go:32`). `chat.send` and `sessions.send` normalize input, preprocess attachments and call `dmBus.SendDM`; their acknowledgement is not local run admission, and the decoded idempotency key is not enforced there. `ChatStream` owns run sequences and terminal state. `chat.history` reads daemon transcript state and projects full, delta and older pages; its cursor binds a transcript prefix, not a gateway event sequence. | Preserve legacy methods. Add a separate, explicitly receipted local-turn admission path for the outbox. Reconcile all other read models from snapshots. |
| Configuration | `config.get` returns `config.Redact(cfg)` plus a hash of the unredacted document. `ConfigSchema` returns paths and live summaries. `commitRuntimeConfigMutation` (`cmd/metiqd/control_rpc_config.go:67`) serializes normalize, validate and managed-settings checks, local-file persistence, repository persistence, live apply and restart scheduling. `config.put` and `config.apply` can overwrite secrets with redaction markers. | Add a safe desktop projection and a field-edit contract over the existing commit path; retain legacy API shapes. Use domain RPCs where they already own a resource. |
| Tasks and users | `handleTaskRPC` (`cmd/metiqd/control_rpc_tasks.go:17`) delegates task writes to the task service, diagnostics to projections and subagent delivery recovery to `SubagentRegistry` (`cmd/metiqd/runtime_semantics.go:326`). `TaskSpec`, `TaskRun` and `PlanSpec` already separate definitions, attempts and revisioned plans. `board.*` owns session widgets, not task ordering. `users.self` can materialize a durable profile; `users.setRole` validates a configured role name (`cmd/metiqd/control_rpc_users.go:173-177`) but does not change effective WebSocket grants. | Add constrained task editing, canonical task invalidation, plan reads and opt-in server-side role ceilings. Do not rewrite orchestration, infer grants from rows, or conflate task status with board position. |
| Install and trust | A separate, loopback-only `setup.*` service whose one-time setup token is printed once. Activation seals the onboarding state and switches to normal startup. Dec-D8 pairing then uses a same-user private bootstrap token or an operator-issued code, and stores the device token before declaring success. `daemonservice.Backend` (`internal/daemonservice/service.go:72-79`) and `metiq daemon … --json` own supervisor operations, which report process state, not gateway readiness. `update.Checker` (`internal/update/checker.go:33`) only checks tags. | Reuse setup, pairing and supervisor ownership. Add a private desktop launch handoff, provider verification and verified binary distribution. Never treat a supervisor result or a successful WebSocket upgrade as readiness. |

### 2.2 The apps today

Both apps are operator clients of an already-running loopback daemon. They share the gateway v4 wire contract, the native profile schema and conformance fixtures, and no code.

**Linux (`apps/linux`, about 9.8k LOC, 53 files).**
- Meson project. `src/client/` builds the installed `libmetiq-client` (libsoup/GIO transport, schema codec, identity, vault, profiles, read-model helpers) with header and pkg-config (`apps/linux/meson.build:1-23`). `src/app/` is the GTK shell, controller, bootstrap trust checks and optional signer panel (`src/app/meson.build:1-35`). `node/` builds `libmetiq-node` (portal capture, optional PipeWire). `src/relaychat/` is a separate static library, off by default (`meson_options.txt:1-2`). Minimums: GTK 4.14, libadwaita 1.5, GLib 2.80 (`meson.build:47-56`).
- State lives in plain structs, not GObjects. Sessions use `GtkStringList` behind `GtkSingleSelection` (`main.c:342-396,737-775`).
- One `AdwNavigationSplitView` (sessions sidebar, chat detail) from `data/window.ui:5-176`. There is no `AdwViewStack` and no route registry. Dialogs are built in code; settings is an `AdwPreferencesDialog`. Daemon switching selects one connection; there are no parallel daemon views.
- Reconnect uses client-owned exponential backoff from 250 ms to 30 s (`src/client/client.c:742-756`). Owner, generation and selection fences reject stale work (`controller.c:480-558`).
- Loopback rule: the controller rejects any transport other than `local` (`src/app/controller.c:636`, with trust checks in `src/app/trust.c:53-97`). The profile store already validates three transports, `local`, `fips` and `relay-chat` (`src/client/profile-store.c:36-49`), and the client supports qualified WSS (`client.c:213-219`).
- `pair_profile` saves a new profile row before pairing has produced a device token (`src/app/main.c:450-456`).
- Disk: `$XDG_CONFIG_HOME/metiq-desktop/profiles/<uuid>.json` (mode 0600) plus a `selected` file; device seeds and tokens in libsecret (`src/client/profile-store.c:120-139`, `src/client/vault.c:65-122`). No offline store.
- Background: `GApplication` hold, optional libportal autostart with `--background` (`main.c:809-816,889-917`). No tray and no `GNotification` use.
- nostrc use is limited to static `nostr >= 2.5.2`, `nip44`, `nip59` and `nip19` inside relay chat (`src/relaychat/meson.build:1-13`). The app does not consume `nostr-gobject` or `nostr-gtk`.
- Tests inject replies and events explicitly (`tests/controller.c:19-49`); conformance runs scripted sockets and an isolated daemon.

**macOS (`apps/macos`, about 6.1k LOC, 47 files).**
- SwiftPM, Swift 6, macOS 15+. Targets: `MetiqKit` (gateway v4 transport, wire and read models, profiles, vaults, FIPS peer address, experimental relay chat), `MetiqIdentity` (NIP-46, libsecp256k1, CryptoSwift), `MetiqNode` (ScreenCaptureKit/AVFoundation capture, not linked into the app), `MetiqApp`, `MetiqConformance` (`Package.swift:1-27`).
- `protocol OperatorConnection` (`Sources/MetiqApp/AppStore.swift:5`) is the injected seam for tests. Requests pass through `DesktopRequests.validate` (`Sources/MetiqKit/ReadModels.swift:142`, called at `GatewayConnection.swift:203`).
- Pushes arrive on a bounded async stream and either update previews or invalidate authoritative reads (`AppStore.swift:250-278,320-339`).
- Scenes: `Window`, `Settings`, `MenuBarExtra` (`MetiqApp.swift:60-91`). `MainWindow` is a session-only `NavigationSplitView` with conditional detail and no section router (`Views.swift:4-79`).
- Loopback rule: `DaemonProfiles.options` throws for any transport other than `.local` (`Sources/MetiqApp/DaemonProfiles.swift:15-19`); `NativeProfile` enforces literal `ws://127.0.0.1` or `ws://[::1]` (`Sources/MetiqKit/NativeProfile.swift:22-34`).
- Reconnect: six attempts, 250 ms exponential backoff capped at 8 s (`GatewayConnection.swift:173-192`).
- Disk: `~/Library/Application Support/Metiq/Profiles/<uuid>.json`, credentials in Keychain (`NativeProfile.swift:46-119`, `DeviceVault.swift:53-85`). No offline store.
- The menu bar shows connection phase and opens windows. `LSUIElement` is set. No notifications, login item, App Intents or deep links (`MetiqApp.swift:81-96`).
- `build-app.sh` assembles `Metiq.app` without signing, entitlements, sandbox or notarization (`build-app.sh:3-35`).

**Shared client contract.** `docs/protocols/gateway-v4-client-contract.md` and `docs/clients/native-app-state.md` require: subscribe before loading; fence UI writes by connection owner, generation and selection epoch; treat overlapping approval events as invalidations; window close backgrounds the app; explicit Quit disconnects without aborting daemon runs. Trust bindings (endpoint, transport, expected peer) are immutable within a profile, and credentials are bound to profile and role (`native-app-state.md:12-23,37-81`). V1 persists no transcript cache, approval rows, run previews or grants (`native-app-state.md:3-8`).

### 2.3 Daemon surfaces the apps can already use

**First-run setup over a loopback WebSocket.** Methods `setup.detect`, `setup.auth.start`, `setup.prepare.start`, `setup.verify`, `setup.activate` (`internal/gateway/methods/schema_methods.go:6-10`; handlers in `cmd/metiqd/first_run_onboarding.go` and `cmd/metiqd/onboarding.go`). The CLI wizard is a client of these (`cmd/metiq/onboard_cmd.go`).
- Steps: generate a key, import an `nsec`, or pair a NIP-46 `bunker://` signer; then relays, workspace, provider id, API key and model, with an optional FIPS endpoint or NAT signalling; then verify (relay REQ probe, signer can sign, NIP-65 publish, provider enabled with credentials present, no live provider call); then activate.
- Activation writes identity, relay union and gateway bearer to `bootstrap.json`, and relay policy, provider credentials, workspace and model to `config.json`.
- The setup listener serves only the `setup.*` methods and binds the configured gateway address. After `setup.activate` the same process shuts that listener down and continues into normal startup (`cmd/metiqd/first_run_onboarding.go:137-177`, `cmd/metiqd/main.go:555`).
- Pre-identity setup is a separate loopback-only flow (`docs/security/pre-identity-onboarding.md`). There is no unattended or JSON wizard mode.

**Service management.** `internal/daemonservice`: launchd agent `~/Library/LaunchAgents/com.metiq.metiqd.plist`, systemd user unit `metiqd.service`, and a Windows SCM service `Metiqd` that needs elevation, `NT SERVICE\Metiqd`, an explicit bootstrap and state home, and pre-provisioned ACLs. The CLI exposes `metiq daemon install` and `metiq daemon --service start|stop|restart|status|uninstall` with `--json`, plus `--autostart` and `--service-identity` (`cmd/metiq/daemon_service_cmd.go:38-42`). The daemon locks its state directory at startup (`cmd/metiqd/main.go:491-510`).

**Updates.** `internal/update/checker.go` compares the latest GitHub release tag against `DefaultCheckURL`, which still points at `metiq-org/metiq` (`checker.go:17`). There is no download, verification or apply step, and nothing for desktop apps. The signed manifest, Sparkle appcast and self-install are open work (beads `swarmstr-j62i.49`, `.50`, `.51`).

**Pairing credentials.** Gateway bearer `gateway_ws_token` in `bootstrap.json` (default `127.0.0.1:18789/ws`); `device.pair.code` issues a ten-minute single-use setup code redeemed through `auth.bootstrapToken` for a device token (`cmd/metiqd/control_rpc_device_bootstrap.go`). Dec-D8 fixes the first-run local trust design.

**Configuration.**
- `config.get` returns `{config, hash, base_hash}`. `config.put` and `config.apply` replace the document. `config.set` edits one dotted key through `ApplyConfigSet` (`internal/gateway/methods/config_mutation.go:9`). `config.patch` walks nested keys through the same setters and is not JSON Merge Patch. All writes accept an optional `baseHash`; omitting it bypasses the guard. Writes return `{ok, hash, restart_pending}`.
- `config.schema` returns field path strings plus live summaries of plugins, MCP servers, agents and channels. It carries no types, enums, sensitivity flags or UI hints (`internal/gateway/methods/config_schema.go`).
- `config.get` masks credentials as `[REDACTED]` (`internal/config/redact.go:22`), and replacement writes do not restore masked originals.
- `config.updated` is emitted from two places in `cmd/metiqd/main.go` (`:7314`, `:7344`).
- Every config commit decides for itself whether to restart. `commitRuntimeConfigMutation` calls `scheduleRestartIfNeeded` (`cmd/metiqd/control_rpc_config.go:82`), which queues a restart after a default 500 ms when the default model, the providers or the extensions changed (`cmd/metiqd/main.go:8453-8466`, `internal/policy/dm.go:134-148`). `restart_pending: true` therefore means a restart is already queued. `gateway.restart.preflight` and `gateway.restart.request` exist for explicit restarts (`schema_methods.go:269-270`).
- Other areas: `models.{list,authStatus,probe,authLogout}`, `secrets.store.{list,set,delete}`, `secrets.{resolve,reload}`, `channels.{list,status,start,stop,logout,join,leave}`, `channels.pairing.{list,approve,dismiss}`, `plugins.{list,inspect,uiDescriptors,search,install,update,uninstall,setEnabled,refresh}`, `plugins.registry.{list,get,search}`, `skills.{status,bins,search,detail,securityVerdicts,skillCard,install,update}`, `skills.upload.{begin,chunk,commit}`, `mcp.{list,get,test,authStatus,put,remove,reconnect}`, `mcp.auth.{start,refresh,clear}`, `agents.{list,active,create,update,delete,assign,unassign}`, `agents.files.{list,get,set}`, `cron.{get,list,status,runs,history,add,update,remove,run}`, `environments.{list,status,create,destroy}`, `usage.{status,cost}`, `health`, `status`, `doctor.memory.status`.
- Interactive setup: `whatsappweb.auth_status`, `whatsappweb.auth_qr`, `whatsappweb.auth_pair_code`, `whatsappweb.logout`; MCP OAuth through `mcp.auth.start`, which returns `authorize_url` and `callback_url`. There is no generic channel OAuth flow.
- Events: `events.subscribe`, `events.unsubscribe`, `events.list`. Topics include `sessions.changed`, `session.placement`, `config.updated`, `plugin.loaded`, `plugin.surface.changed`, `mcp.lifecycle`, `channel.pairing.requested`, `channel.pairing.resolved`, `cron.tick`, `cron.result`, `board.changed`, `task`, `task.suggestion` (`internal/gateway/ws/event_bus.go:37-151`), and `operator.input.requested` / `operator.input.resolved` (`internal/gateway/ws/operator_input.go:15-16`). There is no channel-health topic.
- Bindings: `docs/protocols/schema/gateway-v4/gateway.schema.json` covers envelopes and selected payloads, not every RPC. `hello-ok` advertises `methods`, `events` and `features`, including `chatHistoryDelta` (`internal/gateway/protocol/frames.go:93-96,137`). The Go registry is `internal/gateway/methods/method_registry.go`. Contract tests live in `internal/gateway/protocol/contract/`, driven by `scripts/client-conformance.sh`.

**Chat.** `agent` (the desktop composer path), `chat.send` / `sessions.send`, `chat.abort` / `sessions.abort`, `sessions.steer`, `sessions.steerTarget`, `chat.steerNow`, `chat.history`, `sessions.messages.subscribe`. Typed `chat` events (`status`, `delta`, `final`, `aborted`, `error`, usage) and side events `chat.message`, `thinking.delta`, `tool.start/progress/result/error`, exec and plugin approval requested and resolved, question requested and resolved. History returns the latest 50 (max 500), pages backward with `olderCursor`, reports `inFlightRun`, and returns an append delta for `cursor` / `knownState` only when the prefix still matches (`cmd/metiqd/control_rpc_chat_history.go:174-181`, `internal/gateway/methods/schema_sessions.go:104`). Attachments are inline; `attach.grant/revoke` and `artifacts.list/get/download` exist. Sessions can be incognito (`internal/gateway/methods/schema_sessions.go`, `internal/gateway/sessioncoord/`).

**Tasks and planning.** Durable tasks link goal, plan, session, parent and subtasks, dependencies, assigned agent and runs. States: pending, planned, ready, in progress, blocked, awaiting approval, verifying, completed, failed, cancelled. `TaskSpec` (`internal/store/state/models_tasks.go:718`) has no revision field; `PlanSpec` does (`internal/store/state/models_plans.go:173-178`). Methods: `tasks.{create,get,list,cancel,retry,dismiss,resume,doctor,summary,trace}` (`schema_methods.go:132-142`), `board.get/update`, `taskSuggestions.{list,create,accept,dismiss}` (`schema_methods.go:480-483`).

**Identity, roles and agents.**
- Handshake: `connect.challenge`, then `connect` with the nonce; signed Ed25519 device identity; roles `operator` and `node`; operator scopes read, sessions.read, write, admin, approvals, questions, pairing; `hello-ok` returns effective grants.
- Devices: `device.pair.{code,setupCode,list,approve,reject,remove,rename,setupStatus}`, `device.token.{rotate,revoke}`, `device.scopes.{requestUpgrade,waitUpgrade}`.
- Users: `users.self`, `users.list`, `users.linkEmail`, `users.setDisplayName`, `users.setAvatar`, `users.setRole`, `users.prefs.get/set`. A profile row is keyed by authenticated caller identity. The ledger does not partition config, sessions, secrets or memory, and named `gateway.roles` do not grant scopes.
- Agents: `agents[]` carries id, model and provider, workspace, prompt, tool profile, memory scope and `dm_peers` (`internal/store/state/models_config.go`). Sessions store an agent id; a turn can target an agent explicitly.
- Several daemons on one machine need separate keys, ports and state homes. Separate bootstrap files alone do not separate state, because startup locks the state directory (`docs/gateway/multiple-gateways.md`, `cmd/metiqd/main.go:491-510`).
- Remote: the gateway listener is plaintext with a configurable bind; docs recommend Tailscale, SSH forwarding or TLS termination (`docs/gateway/remote.md`). Dec-D3 chooses authenticated v4 WebSocket over the FIPS IPv6 interface for full remote control and Nostr relay chat for asynchronous chat, with no RPC over relays. FIPS remote is open work (beads `swarmstr-j62i.38`, `.35`).

**Voice, terminal, worktrees, Canvas, contributed UI and memory** (traced for phase 9; W9.1 freezes the payloads).
- **Talk.**
  - Methods: `talk.config` (admin read), `talk.mode` (write; broadcasts `talk.mode`), `talk.catalog` (read), `talk.speak` (write; returns inline base64 audio with a format), eleven `talk.session.*` methods and five `talk.client.*` methods, all operator write (`internal/gateway/methods/schema_methods.go:375-421`, `internal/gateway/methods/descriptors.go:119,322-342`).
  - The client owns the microphone and playback. `talk.session.*` relays audio through a provider connection the daemon owns. `appendAudio {session_id, audioBase64}` is decoded and forwarded unchanged. Output arrives as owner-only `talk.session.audio {sessionId, audioBase64, format}`, with `talk.session.state`, `.transcript` and `.closed` (`internal/gateway/talk/session.go:24-27,219,366-377`).
  - `talk.session.create` returns `sessionId`, `mode`, `transport` and `provider`, and no input audio format (`session.go:192-195`). On the relay transport, `endTurn` changes state and sends nothing to the provider (`session.go:337-362`).
  - `talk.client.*` instead mints a short-lived provider secret for a WebRTC connection the client makes itself. Managed rooms have no production transport installed. Provider keys stay in the daemon.
  - `talk.catalog` reports an empty realtime and transcription inventory, because those registries are not wired into it (`cmd/metiqd/control_rpc_talk.go:87-93`).
  - The schema allows about 4 MiB of audio per chunk (`internal/gateway/methods/schema_talk.go:14-15`), but a WebSocket message is capped at 1 MiB by default (`internal/gateway/ws/runtime.go:229-230`). A disconnect closes the owner's talk sessions.
  - `voice.wake` is an event raised when a client or node reports a wake. Detection is not daemon-side. The Web UI has no talk integration.
- **Terminal.**
  - Methods: `terminal.{open,input,resize,close,attach,list,text,upload}`, all operator admin (`descriptors.go:435-442`). The daemon starts the user's shell in the resolved agent workspace on the daemon host, unconfined (`confined: false`, `internal/gateway/terminal/manager.go:275`).
  - Output arrives as owner-only `terminal.data {sessionId, seq, data}`. `data` is a JSON string cut at 16 KiB read boundaries, and `seq` counts UTF-16 units (`manager.go:34,40-47,291-297`). The stream is not byte-preserving: a multi-byte character split across two reads is corrupted.
  - `attach` takes ownership and replays the last 256 KiB; a second viewer cannot share a session. At most 12 sessions run at once (`manager.go:30-32`).
  - An owner's disconnect kills its sessions (`manager.go:409-420`). An event-queue overflow drops the whole connection (`internal/gateway/ws/runtime.go:363-388`).
  - The Web UI renders into a `<pre>` with its own escape handling, not a terminal emulator (`internal/webui/src/js/terminal.js:1-4`).
- **Worktrees and review.**
  - Methods: `worktrees.list` (read), `worktrees.branches` (write), and `worktrees.create`, `.remove`, `.restore`, `.gc` (admin) (`schema_methods.go:440-445`, `descriptors.go:446-451`). Worktrees are created manually and are not linked to sessions, tasks or agents.
  - No `worktrees.*` method returns status or a diff. `git_status` and `git_diff` exist only as agent tools (`cmd/metiqd/main.go:1195-1196`).
  - `sessions.files.list` derives touched files from a session's whole tool history. `sessions.files.get`, `.download` and `.preview` read session workspace content. `sessions.diff` compares compaction checkpoints, not Git state. The Web UI's Worktrees view is a list.
- **Canvas.**
  - A canvas is a named in-memory document `{id, content_type, data, updated_at}` whose type is `html`, `json` or `markdown` (`internal/canvas/host.go:17-30`).
  - Methods: `canvas.get`, `.list`, `.update`, `.delete` (`schema_methods.go:323-326`). `canvas.update` is also an event (`internal/gateway/ws/event_bus.go:118`); a delete emits nothing.
  - The Web UI previews HTML in a script-disabled frame, but tests for the type `text/html`, so an `html` canvas shows there as text (`internal/webui/src/js/operator-views.js:82-93`).
  - `internal/canvas/httphandler.go` is a separate file server. It is not mounted, has no authentication of its own, and does not verify the origin of its live-reload socket.
- **Boards, MCP apps and plugin UI.**
  - Board widgets have four kinds: `html`, `plugin`, `mcp-app`, `canvas-doc` (`internal/gateway/board/board.go:21-26`).
  - An `html` widget is served from `/__metiq__/board/` against a short-lived ticket bound to instance and revision, under a sandboxing CSP, with network access denied except for granted origins. The host page relays ticket-scoped `postMessage` requests (`internal/gateway/board/ticket.go`, `internal/gateway/board/framehost.go`, `internal/webui/src/js/surfaces.js`).
  - `mcp.app.view` returns the HTML of a `ui://` resource with tool input and result, an expiry and capability flags. Six handle-scoped `mcp.app.*` methods serve the app (`schema_methods.go:455-463`); `callTool` and `updateModelContext` need operator write (`descriptors.go:461-467`). No client hosts MCP app HTML today.
  - `plugins.uiDescriptors` returns metadata only: widget IDs, titles, a presentation of `card`, `full-bleed` or `frameless`, and binding and action IDs (`internal/plugins/manifest/surface.go:72`).
- **Memory.**
  - Methods: `memory.search {query, limit}`, `memory.get`, `memory.status` (read), `memory.intents.arm/cancel` (write), `memory.forget` (admin), `memory.compact`, and `doctor.memory.status` (`schema_methods.go:29-35`, `descriptors.go:193-198`).
  - Records carry text, tags, provenance, a scope and a type, and supersession links `supersedes` and `superseded_by` (`internal/memory/record.go:109-110`). There is no other edge type.
  - Operators have no list method and no write method: `memory_store` and `memory_write` are agent tools (`cmd/metiqd/main.go:842-845`).

### 2.4 Gaps the requested features expose

1. **No typed config schema.** Form-driven settings need types, enums, defaults, sensitivity and restart flags per field.
2. **Secret redaction breaks whole-document writes.** A client that reads `config.get` and writes `config.put` loses redacted credentials.
3. **No receipted admission for a local turn.** The composer's `agent` call has no client-supplied identity that survives a lost reply, so a queued send that is retried after an ambiguous failure can launch twice. `chat.send` decodes an idempotency key (`schema_sessions.go:708-745`) without enforcing it, and is a DM path in any case. `native-app-state.md:82-85` already says unknown mutation outcomes are unsafe to retry. The `agent` handler also ignores a requested agent and resolves it from the session (`cmd/metiqd/control_rpc_agents.go:47-60`), runs an unknown session on a stateless path with no transcript (`:98-107`), and assigns run IDs as timestamps held only in memory (`:90-91`).
4. **No event catch-up cursor.** WebSocket frame sequences are connection-local and chat sequences are per-run. Only chat history has a real cursor.
5. **Tasks have no update RPC, no revision and no plan read.**
6. **No channel-health event.** `channels.status` must be re-read.
7. **User profiles are metadata, not enforcement.** Role names do not constrain grants.
8. **The wizard has no provider liveness check**, no unattended mode, and hands its setup token to the terminal.
9. **The Windows service path** needs elevation and inputs the wizard's generic autostart path does not supply.
10. **The update pipeline** has no download, verify or apply step.
11. **`metiq doctor`** is CLI-only, and its bootstrap fallback path differs from the daemon's (`cmd/metiq/doctor_cmd.go`).
12. **Config writes restart the daemon on their own.** A client cannot save a provider change without triggering a restart 500 ms later.
13. **The setup process does not exit after activation**, and its listener cannot pair, so a graphical wizard has no defined endpoint to pair against.
14. **macOS reconnect gives up after six attempts** (`GatewayConnection.swift:173-192`), which would strand a queued outbox.
15. **Terminal output is not byte-preserving, and a terminal dies with its connection.** A native emulator widget cannot be fed correctly or survive a reconnect.
16. **Talk sessions declare no audio format**, the catalog under-reports providers, and a relay turn cannot be ended explicitly.
17. **No Git status or diff for a worktree** outside agent tools.
18. **Memory has no operator list or write method**, and its only links are supersession links.
19. **Canvas deletion emits no event**, and no client hosts MCP app views.

### 2.5 nostrc (`/Users/bizarro/Documents/Projects/nostrc`)

- **Installed libraries (pkg-config):** `nostr` (events, keys, tags, filters, relays, `SimplePool`), `libnostrgo`, `libnostr-json`, `nostr-gobject-1.0` (async relay and profile services, `GNostrPool` with per-relay EOSE callbacks, `GNostrSubscription` with ordered EVENT/EOSE/CLOSED signals, `GNostrStore` / `GNostrNdbStore`), `nostr-gtk-1.0` and `nostr-gtk-portable-1.0`, `nip46`, `nip46-glib`, `nip44`, `nip59`, `blossom`, `marmot`, `marmot-gobject-1.0`, `nostr-publish`, `grotto-panels-0`, `grotto-control-client-0`.
- **Installed widgets:** `NostrGtkTimelineView`, `NostrGtkTimelineTabs`, `NostrGtkComposer`, `GnNostrReferenceCard`, `GnOgPreviewCard`, `GnNip34IssueView`, `GnMediaViewer`, `GnVideoPlayer`, Markdown/Pango content renderers; `GrottoIdentityPanel`, `GrottoAppsPanel`, `GrottoActivityPanel`, `GrottoRemotePanel`.
- **App-local, not installed:** profile rows and panes, note cards, thread view, `GnostrLogin`, DM inbox and conversation views (`apps/gnostr/src/{ui,widgets}/`); QR scanner and display sheets (`apps/grotto/src/`); Groundhog's conversation store on a hand-written `GListModel` feeding a `GtkListView` (`gnome/groundhog/src/app/gh-conversation-store.c`, `gnome/groundhog/src/ui/gh-conversation-view.c`), agent event rows for kinds 1200/1201/1202, the StatusNotifierItem tray helper (`gnome/common/gn-status-notifier.[ch]`, `gnome/groundhog/src/app/gh-tray.c`), `GNotification` use (`gnome/groundhog/src/app/gh-notifier.c`), and the background portal (`gnome/groundhog/src/app/gh-background.c`).
- **Platform reach:** macOS core CI and Grotto DMG packaging. Windows MSYS2/MinGW validation builds Grotto and its daemon only, and excludes GNostr, Groundhog and Marmot. There are no Swift or C# bindings.
- **Consumption:** `dependency('<module>')` through pkg-config; no Meson wrap. Dec-D5 statically links a pinned nostrc commit into `metiq-desktop`.

### 2.6 Reference UX

**OpenClaw** (checkout `6462ce248`).
- Control UI navigation: Home, New Session (agent and workspace), session sidebar with pins and groups, Dashboards, Usage, Automations, Threads (Projects, Worktrees), Systems, Meetings, Customize (plugins, skills, workshop, templates), Portals, and a separate Settings (`ui/src/app-navigation.ts`).
- Chat: inline streaming, expandable tool cards with shell output and edit diffs, model and thinking controls, attachments, slash commands, side chat rail, Cmd/Ctrl+K cross-agent palette, rewind and fork, session snooze.
- Configuration: curated settings over schema-driven forms with an Advanced raw JSON5 editor; Channels shows account status and QR login.
- Onboarding: Quick start versus Custom; detects existing credentials and local models; the chosen route must pass a real completion before it becomes the default; provider OAuth, API key or token; background service defaults on. The macOS app prepares a managed runtime, starts a local gateway, offers This Mac / another computer / later, and requests permissions when needed rather than as a first-run checklist.
- macOS app: status icon reflects active jobs and health; the menu offers Quick Chat, recent sessions, paired devices, automations, usage and cost; saved gateway profiles with a primary, per-gateway health, independent windows, Cmd-1..9 to focus a gateway; Sparkle updates; deep links; notifications.
- Windows uses a tray Hub with native chat; its service is a Scheduled Task with a Startup-folder fallback.
- Web content in its native apps: the macOS main window hosts the web Control UI in a `WKWebView`, with native menus, onboarding, Quick Chat and voice overlays around it. Canvas is a `WKWebView` fed by a custom `openclaw-canvas://` scheme. The Linux app is Tauri on WebKitGTK. The terminal is web.
- Voice on macOS: AVFoundation capture, Apple Speech for wake and push-to-talk, and `AVAudioEngine` playback of PCM relayed through the gateway.

**Hermes** (`hermes-agent-main`).
- Electron and React desktop that runs `hermes gateway ensure` and keeps the gateway alive after quit.
- Navigation rail: Chats, Agent settings, Capabilities (skills, connectors, plugins, tools), Library (artifacts), Routines (schedules), plugin pages; Settings for providers, models, safety, memory, messaging, machines.
- Onboarding: appearance, model connection check, keep a working provider or pick one, skippable and resumable, ends on an unsent draft. The Telegram QR flow creates the bot, detects the user id for the allowlist and restarts the gateway.
- Chat: streamed reasoning and tool rows, inline approval cards (once, session, always, deny), searchable model picker with favourites, drag-and-drop attachments, session search, reopen last chat.
- Planning: the agent todo list as expandable Tasks above the composer, live subagents with Steer and Stop, a Kanban plugin with assignees and dependency-driven dispatch, Routines with history.
- Profiles are presented as agents grouped by machine (local, remote, SSH, cloud); "Applies to" scopes settings without switching chats.
- OS: minimize to tray, native notifications, global Quick Entry, floating HUD.
- Distinctive details: "Worked for…" folding, a gateway-owned editable queue that survives restarts, prompt timeline, per-chat reading position, context meter by source.
- Components: xterm.js with node-pty for the terminal, d3-force on a 2D canvas for the memory graph, simple-git with React diff rows for review, CodeMirror for file previews. Plugin pages load into the renderer without a separate sandbox.

Neither reference builds these surfaces with a native toolkit. This plan takes their feature set, not their toolkit choice.

### 2.7 Platform facts (external research; confirm versions at implementation time)

- **Windows.** WinUI 3 / Windows App SDK is the native toolkit (C# or C++/WinRT); it cannot host GTK widgets. GTK4 and libadwaita build on Windows through MSYS2 or gvsbuild but give Adwaita styling, not Fluent, and need separate IME, Narrator and high-contrast testing. Tray is `Shell_NotifyIcon` with a message window, re-added after an Explorer restart. Toasts with actions go through `AppNotificationManager`. Autostart uses manifest `StartupTask` for packaged apps. Secrets use Credential Manager or DPAPI. Signed MSIX updates go through App Installer. A per-user process suits session-scoped work; SCM services run in Session 0.
- **macOS.** `MenuBarExtra` `.menu` for commands and `.window` for rich content; a menu-bar-only app can terminate if the extra is removed, so daemon lifetime must not depend on it. `UNUserNotificationCenter` categories for actions. `SMAppService` registers a login item or a bundled per-user LaunchAgent. Sparkle 2 for updates; nested Go helpers must be Developer ID signed before the outer bundle, with hardened runtime and notarization. GRDB gives explicit SQL and migrations.
- **Linux.** StatusNotifierItem is hosted by KDE; stock GNOME Shell needs an extension, so a tray must be optional. GNOME 44+ Background Apps is a management surface, not a tray. `GNotification` supports action buttons. Autostart uses XDG autostart or the Background portal. Flatpak cannot supervise a host systemd unit without `flatpak-spawn --host` (Dec-D5 defers Flatpak).
- Links are in §11.

### 2.8 Prior art and conventions

- `docs/plans/metiq-parity-native-2026-12-17.md`, epic `swarmstr-j62i`. Merged so far: the v4 contract and Go/C/Swift conformance runners, both operator apps (pairing, profiles, streaming chat, approval reconciliation), signer settings, the paired node runtime, Linux portal stills and relay-chat fixtures. Pending: manual QA and HIG review, FIPS desktop transport, production relay chat, signed release, update and self-install.
- Open beads this plan depends on or touches: `swarmstr-guvx` (GTK manual QA, HIG, CI), `swarmstr-4b9z` (macOS manual QA, CI), `swarmstr-hyj0r` (macOS conformance cancellations), `swarmstr-j62i.38` (remote v4 over FIPS), `swarmstr-j62i.35` (FIPS v0.6.0 sidecar, in progress), `swarmstr-uzwv` (register relay-chat rumor kinds), `swarmstr-b0yhf` (NIP-46 ignores CLOSED), `swarmstr-ivy2`, `swarmstr-43xx.5`, `swarmstr-43xx.6`, `swarmstr-j62i.49`, `.50`, `.51`.
- A Tauri shell and a shared cgo client core were both evaluated and rejected (`docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md`). That rejection stands: DD8 admits a web view as a component only. Section 8 of the same document ranks Swift Nostr libraries; W5.7 supersedes that ranking.
- Repository guardrails (`AGENTS.md`): no polling, no timeout-based completion, EOSE-aware backfill, handle OK, CLOSED and AUTH, dedupe by event id, event-driven tests without sleeps, subscription cleanup, exponential backoff on reconnect.

### 2.9 Evidence boundary

Handler files outside the excerpts read for this plan are known through the summaries above. Before fixtures are frozen (W1.1), trace the actual `agent` admission and launch boundary, the setup activation and listener handoff, method-descriptor registration, session ACL filters, the task and plan repository APIs, provider adapter checks, and native codec locations. Use handler tests and live requests to establish behaviour; presence in the method catalog is not evidence. Where this plan proposes a new path and the surrounding implementation was not read line by line, it names the insertion symbol rather than a line number.

## 3. Decisions

### DD1. Native workspace, with one runtime context per paired binding

**Linux.** Keep C and Meson. `Desktop` becomes the application owner. A plain `DaemonContext` struct (new) wraps the existing `AppController` and `MetiqClient`. A `WorkspaceWindow` (new) owns the route, the selected daemon, agent and session, and a presentation epoch. Plain structs remain appropriate for lifecycle owners confined to one `GMainContext`; use GObject row values and `GListModel` only where GTK needs change notifications. Use an adaptive `AdwNavigationSplitView` with section navigation and detail stacks, `AdwToolbarView`, and `AdwPreferencesDialog` for app preferences. Use inline errors for failed reads, a banner for sustained offline or denied states, and toasts for transient confirmations. Follow the GNOME HIG for focus, accessible labels, destructive confirmations and narrow-width navigation.

**macOS.** Keep `AppStore` as the `@MainActor` application owner. Extract a `@MainActor @Observable DaemonContext` (new) from its connection driver, grant and read slots. `WorkspaceState` (new) is observable and window-owned. Use `NavigationSplitView`, typed destinations, SwiftUI `Settings`, and AppKit where platform integration requires it. `GatewayConnection` stays in `MetiqKit`; views never call it directly.

**Windows.** Use C# with WinUI 3, a packaged per-user app, `NavigationView`, and a `DispatcherQueue`-owned workspace model. Use `ClientWebSocket` with a single receive loop, a single serialized writer, bounded channels, strict request models and OS-backed credential protection. Use a pinned, maintained Ed25519 library verified against the shared signing vectors; do not implement signing primitives.
- *Rejected: C++/WinRT.* It offers little benefit without a shared native toolkit to interoperate with.
- *Rejected: GTK4/libadwaita on Windows.* It would reuse widgets at the cost of Fluent behaviour and Windows accessibility integration, which contradicts "fully native".

**Nostr libraries.** The rule: nostrc on Linux, and a qualified platform-native library on macOS and Windows. Nostr code serves two features only, the NIP-46 remote signer client and encrypted relay chat (NIP-44 v2, NIP-59, NIP-17). The gateway connection needs none.
- **Linux.** Consume the pinned `nostr`, `nostr-gobject-1.0`, `nostr-gtk-1.0`, `nip46` and `grotto-panels-0` modules for Nostr-facing features. Reuse the Groundhog conversation-list, notification, tray and portal patterns, or its license-attributed helpers.
- Link each nostrc module only in the row that gives it a named consumer: `nostr`, `nip46` and `grotto-panels-0` for the signer panel (W5.6); `nostr-gtk-1.0` for Markdown and media rendering in the chat timeline, where it accepts daemon-owned content (W6.5); `nostr-gobject-1.0` with production relay chat, which is tracked outside this plan.
- Reuse a GTK renderer or composer where it accepts daemon-owned content without requiring a Nostr event. Do not turn v4 transcripts into synthetic Nostr events.
- **macOS.** The app carries its own protocol code today, in `MetiqIdentity` on libsecp256k1 and CryptoSwift. W5.7 qualifies a Swift library to replace that code and W5.8 migrates to it. Key custody does not change: keys stay in Keychain under Dec-D9. Shortlist, in evaluation order:
  - `swift-nostr`: pure Swift, MIT. Lists NIP-01, 17, 19, 42 (with retry after `auth-required`), 44, 46 (both `bunker://` and `nostrconnect://`) and 59. Needs Swift 6.3 and macOS 14. A small single-maintainer project.
  - `nostr-sdk-swift`: the rust-nostr SDK through UniFFI, MIT. The widest coverage. Its publisher calls it alpha, and the XCFramework archive is about 233 MB before slicing.
  - `nostr-sdk-ios`: pure Swift, MIT. Its own checklist leaves NIP-42 and NIP-46 open, and its last release is from February 2025.
- **Windows.** W5.7 records the choice for C#. W5.9 then builds the Windows NIP-46 signer settings and the experimental relay-chat adapter on that library, to the level Linux and macOS have. Gateway features still need no Nostr code. Shortlist:
  - `Nostr.Sdk`: the rust-nostr SDK through UniFFI for C#, MIT, with Windows x64 and ARM64 binaries. Alpha. The multi-platform package is about 180 MB before trimming.
  - `NNostr.Client`: managed, MIT. Its relay receive path was found to lack CLOSED and AUTH handling, and NIP-46 support is unconfirmed.
  - `Nostr.Client`: managed, Apache-2.0. No confirmed NIP-44, 59, 17 or 46.
- **Fallback.** If no candidate qualifies on a platform, bind nostrc's C libraries (`nostr`, `nip44`, `nip59`, `nip46`): through a Clang module map on macOS, through P/Invoke on Windows. That path needs per-architecture binaries, a documented ownership ABI (explicit free functions; no GLib types or CRT-owned memory crossing the boundary), callback and thread rules, and code signing. nostrc has no SwiftPM package, and its Windows CI builds only Grotto and its daemon with MinGW. A new hand-written Nostr implementation is not an option on any platform.
- The shortlist reflects package pages and source as read on 2026-12-24, not builds. W5.7 confirms every entry.

**Qualification criteria (W5.7).** A library qualifies only if every row holds on a build in the shipping configuration.

| Criterion | Requirement |
|---|---|
| Relay protocol | NIP-01 REQ, EVENT, EOSE, OK and CLOSED reach the caller as distinct outcomes, including the OK accepted flag and message and the CLOSED reason. NIP-42 AUTH works, including retry after `auth-required`. |
| Encryption | NIP-44 v2 passes the specification's vectors. NIP-59 seals and gift wraps and NIP-17 messages are byte-compatible with nostrc and the daemon on the shared vectors in `docs/protocols/schema/gateway-v4/vectors/`. |
| Signer | A NIP-46 client for both `bunker://` and `nostrconnect://`, with CLOSED handled (compare `swarmstr-b0yhf`). |
| Guardrails | A subscription ends on EOSE or CLOSED, not on a timer. Deduplication by event ID is provided or can be layered. Reconnect uses exponential backoff. Subscriptions are cleaned up on shutdown. A library that forces polling or timeout-based completion fails. |
| Maintenance | A release in the last six months, an answered issue tracker, and a fallback if maintenance stops: a pinned fork under the release owner. |
| Licence | Permissive (MIT, Apache-2.0, BSD) and compatible with the licence the release owner chooses; the repository has no `LICENSE` file today. The GPL-3.0 options found (`nostr-essentials`, Damus's internal code) are excluded. |
| Packaging | Shipped size per architecture, measured after slicing or trimming. ARM64 and x64. Native binaries signed inside the bundle or MSIX, and notarized on macOS. Swift 6 strict concurrency on macOS; trimming compatibility on .NET. |
| Security | Curve operations come from libsecp256k1 or the platform. No key material reaches logs. The record states whether the candidate's NIP-44 code is one of the implementations the published audit covered. |

**Navigation.** Use the same section identifiers on every platform: `overview`, `chat`, `tasks`, `routines`, `library`, `capabilities`, `connections`, `settings`, `diagnostics`. Phase 9 adds a tenth, `workspace`.

| Section | Owns |
|---|---|
| `overview` | Daemon health, active runs, inbox counts, usage and cost summary (`usage.status`, `usage.cost`). |
| `chat` | Sessions and the composer. |
| `tasks` | Task, plan, subagent, board and suggestion tabs. |
| `routines` | Cron jobs and execution history. |
| `library` | Artifacts. From phase 9, canvases and memory. |
| `capabilities` | Plugins, skills and MCP servers. |
| `connections` | Channels, sender pairing, devices and nodes. |
| `settings` | Provider and model, DM policy, agent, environment, user and daemon settings. |
| `diagnostics` | Doctor results, connection state, capability report. |
| `workspace` *(phase 9)* | Terminal, worktrees and review. |

Voice has no section of its own: talk mode lives in the chat composer and Quick Entry.

App-local preferences are separate from daemon configuration. A route carries a section and an optional typed resource ID, never an RPC name. A command palette (Cmd/Ctrl+K) searches the in-memory projections of daemons, agents, sessions and routes; it issues navigation only.

**Ownership and updates.**
- One application registry owns one context per activated profile, shared by its windows.
- Auto-connect only the last selected profile on launch. Selecting or opening another profile activates it without tearing down the first.
- Explicit Disconnect closes that context and pauses its outbox. Window close does neither.
- Use one operator subscription per context, independent of window focus, and a separate role-bound connection for enabled node adapters.
- Every context reconnects after a transport failure with capped exponential backoff and no attempt limit. Trust, auth and protocol failures stop and need explicit recovery. OS network-change events reset the backoff (`NWPathMonitor`, `GNetworkMonitor`, `NetworkInformation.NetworkStatusChanged`); these are events, not polling. The macOS six-attempt limit is removed.
- Every transport callback matches `(profile ID, connection owner, socket generation)` before changing a context.
- Every detail read, confirmation or navigation callback also matches `(window ID, selection epoch, resource ID)` before changing the window or submitting an action.
- A send receipt can update its own durable outbox row after navigation. It cannot clear another draft or mutate another window.
- On Quit: stop new work and notifications, drain cache commits, preserve the node cancellation, report and close ordering from the native-state contract, and await transport closure. Never stop a daemon or resolve its approvals as a side effect of Quit.

### DD2. Profile and transport trust

Admit **literal-loopback `ws`**, **system-PKI gateway `wss`**, and **verified FIPS `ws`**. Keep **relay chat** a distinct, asynchronous chat surface; never route gateway RPCs, bearer tokens or outbox entries through it.
- *Rejected: FIPS-only remote control as the release default.* It would need a host sidecar even for an existing TLS deployment, and `docs/gateway/remote.md` already recommends TLS termination.
- *Rejected: arbitrary plaintext LAN endpoints, and trust-on-first-use certificates.*

| Transport | Binding and dial rules |
|---|---|
| `local` | Preserve v1 literals `127.0.0.1` and `[::1]`, with no peer key. Require explicit Dec-D8 consent for the exact local endpoint and bootstrap pair. Do not offer managed onboarding or local-file token import for a remote connection, including a forwarded endpoint used as remote. |
| `wss` (new) | Require a DNS name or IP with a matching certificate under system trust; port 1–65535 when explicit; a simple path; no URL credentials, query or fragment; no redirects. Pin the configured scheme, host, port and path in the immutable profile, not certificate bytes, so ordinary certificate renewal needs no re-pair. A PKI failure stops dialing: no click-through, no plaintext fallback, no reuse of the local bootstrap token. Pair by authorized setup code. |
| `fips` | Keep the canonical expected server `npub` as the pinned identity. Before reading or sending credentials, validate the key and derived address using the existing libraries and vectors, and require verified routing through the host FIPS transport. Disable proxies and redirects; never fall back to ordinary private IPv6. On the daemon, the dedicated listener uses the same v4 admission; transport peer identity is not a gateway principal. Track the existing FIPS work as a dependency. Ship the option only on platforms that pass live interface and peer verification; show it as unavailable elsewhere, with `wss` as an explicit, separately paired choice. |
| `relay-chat` | Preserve the WSS relay plus the expected daemon Nostr key. Authenticate the inner sender and use a separately consented signer. Keep it experimental until its existing event-contract and live release gates pass. |

**Profile compatibility.**
- Keep writing schema v1 for the three existing discriminators.
- Add v2 for `wss` only, with the same required fields (`schema_version`, `id`, `transport`, `endpoint`, `credential_ref`) and a forbidden `peer_pubkey`. Require exact known keys.
- Keep v2 files in a sibling `Profiles-v2` (macOS) / `profiles-v2` (Linux) directory, so old app versions do not fail when listing known profiles.
- New stores merge by ID, reject conflicting duplicate IDs, and never rewrite v1 on read.
- Keep display label, selection and service association in app-local metadata, not the trust record.
- A trust binding change creates new IDs and fresh vault slots. No cache or outbox migrates to the new binding.
- Windows implements the same schema and vectors from the start.

**Exact native changes.**
- `apps/linux/src/app/trust.c` keeps `app_local_bootstrap` local-only and gains a transport-aware profile constructor.
- `apps/linux/src/app/controller.c` replaces its unconditional local-only branch (`:636`) with a typed transport dispatcher.
- `apps/linux/src/client/profile-store.c` switches on version plus transport and validates `wss` structurally. It does not prove PKI or FIPS reachability.
- `apps/linux/src/client/client.c` preserves the qualified WSS aggregate limits and the direct, no-redirect policy. Add an additive verified FIPS dial path without weakening the existing constructor's plaintext policy.
- `apps/macos/Sources/MetiqKit/NativeProfile.swift` adds `.wss` and version-dependent validation and encoding.
- `apps/macos/Sources/MetiqApp/DaemonProfiles.swift`: `options` produces ordinary local or PKI WSS options, a qualified FIPS dial selection, or an explicit unsupported result. `pair` permits shared-token issuance only for `.local`.
- The validator in `apps/macos/Sources/MetiqKit/WebSocket.swift` behind `GatewayConnection.dial` must admit validated WSS without broadening generic plaintext admission.
- Windows applies equivalent checks.
- Persist a new profile row only after device token storage succeeds. Linux `main.c:pair_profile` currently saves earlier (`:456`) and must be reordered.
- On partial pairing, show credential persistence and recovery status. Never redeem a possibly consumed code automatically.

### DD3. Desktop onboarding and supervisor ownership

**Flow.** The first screen offers **Set Up This Computer**, **Connect to a Daemon**, or **Later**.
- Local setup discovers a verified helper pair or installs a complete verified generation.
- If the machine is already configured, leave the existing daemon untouched and offer pairing.
- For a fresh instance, start a temporary same-user foreground daemon through a verified executable, with explicit bootstrap and config paths. The temporary daemon and the later service share the per-user state directory; the state lock (`cmd/metiqd/main.go:503-507`) guarantees they never run together.
- Wizard states: `discovering`, `installing`, `awaitingSetup`, `identity`, `configuration`, `verifying`, `activating`, `pairing`, `service`, `ready`, `recoverableFailure`.
- A cancelled wizard closes its own transport and stops only a process it launched and still owns.
- Resume committed work with `setup.detect`, not a locally guessed phase.

**Desktop handoff (new, opt-in).** Add to `cmd/metiqd/first_run_onboarding.go` and its startup caller.
- Today the setup listener serves only `setup.*`, and the same process continues into normal startup after `setup.activate` (§2.3). Pairing therefore cannot happen on the setup listener, and the app needs a second endpoint.
- Use a private parent/child pipe (explicit inherited handles on Windows) carrying bounded, versioned frames.
- **Frame 1** carries the loopback setup endpoint and the setup token.
- **Frame 2** is sent after activation, once the normal gateway is accepting connections, and carries its bound endpoint. A startup failure, such as the configured port being held by an unmanaged daemon, is reported in place of frame 2, and the process exits.
- In handoff mode the daemon treats closure of the pipe by its parent as a graceful shutdown request on the normal cancellation path. That is how the app stops the temporary daemon, and it means an app crash cannot leave an unsupervised daemon running.
- Use an OS-assigned port for the setup listener.
- Do not pass the token in argv, the environment, stdout, deployed logs, persisted app state or crash reports.
- Preserve the CLI token output when desktop handoff is not in use.
- To resume after an app crash, a new, explicitly launched same-user desktop setup process may rotate the unsealed token verifier under the existing daemon state lock, preserving the pending phase. Never rotate for a running or sealed instance.
- No public token retrieval or reset RPC.
- Windows uses an owner-restricted DACL and rejects redirected or reparse-point file locations when taking the local trust path.
- Verify sealed, normal startup by authenticating the paired client, not by waiting a fixed interval. Where the GUI owns the child, use the activation receipt and frame 2 as the readiness signal. When attaching to an existing service, reconnect with backoff is a transport operation, not proof of completion.

**Live provider verification (new).** Reuse all five `setup.*` methods and the current revision and verification semantics.
- Add an optional `providerCheck: "live"` request field to `setup.verify`, and an additive `providerCheck` result with `passed | failed | unsupported`, a bounded diagnostic code, and the checked prepared revision.
- Desktop always requests it and requires `passed` for the current revision before activation.
- The daemon runs a minimal non-tool completion through the configured provider and model, with bounded context and output, informed user consent, no user prompt or history, and sanitized errors (`auth`, `quota`, `network`, `model`, `unsupported`).
- No automatic retries. Changing inputs invalidates the result.
- Cancelling the wizard closes its setup connection, which cancels the `setup.verify` request context. A cancelled check returns `failed` with code `cancelled` and is never recorded as `passed`.
- A provider adapter that only validates presence may not claim success.
- CLI requests that omit the field keep the old behaviour.
- Unattended setup is not added in this release.

**Service handoff.** After activation: wait for frame 2, pair explicitly against that endpoint (Dec-D8), close the handoff pipe so the temporary process shuts down gracefully, confirm process exit and state-lock release, register with the verified CLI, start, and authenticate again with the stored device token.
- If registration fails, setup remains committed. Show **Resume Service Setup** or **Use Existing Daemon**.
- Never undo identity or configuration to recover from a service failure.
- Offer service start at login separately from desktop app autostart.

**Per-OS supervision.**
- **macOS.** Use the existing launchd agent through the verified absolute CLI. *Rejected: `SMAppService` for the daemon*, because migrating to a bundle-owned agent would create competing ownership with `internal/daemonservice`. Use `SMAppService` only for the app's own login item.
- **Linux.** Use the existing systemd **user** unit through the verified CLI. No root, no linger, no automatic adoption of legacy units, no control over custom units. Use the existing explicit reconcile path.
- **Windows.** Add `metiq daemon … --user-task --json` (new), backed by Task Scheduler and **run only as the current interactive user**, demand-start by default, with a logon trigger only when requested. Use a fixed owned task name. Verify principal, action and absolute paths before acting. Never elevate and never fall back to a Startup-folder shortcut. Confirm stop through normal daemon cancellation and process exit, not merely task state. Reject concurrent owners through the same daemon state lock. Keep the existing `--service` SCM semantics unchanged, and present SCM as externally administered, with status shown only when query access permits. *Rejected: the elevated SCM service as the desktop default*, because the wizard cannot supply its identity and ACL inputs without elevation.

**Instance rules.**
- Support one desktop-managed local supervisor instance per OS user.
- Additional local processes must be externally provisioned with independently isolated state homes, keys, endpoints and locks. Different bootstrap paths and ports alone are insufficient. On Unix the state directory derives from the home directory and has no flag of its own; `--service-home` exists only in supervised mode (`cmd/metiqd/main.go:487-493`), and `daemonservice.Spec.StateHome` is Windows-only (`internal/daemonservice/service.go:45-52`). An additional instance therefore needs a separate OS user or an externally supervised `--service-home`. The desktop provisions neither.
- Service actions target the registered local instance, not a selected remote profile or an arbitrary loopback profile.
- The service adapter exposes asynchronous `status`, `install`, `start`, `stop`, `restart` and `uninstall` on a local instance descriptor. Serialize mutations.
- On cancellation after dispatch, or on a malformed or missing result, mark status unknown and query before offering retry.
- Do not parse terminal output or forward raw diagnostics that may contain secrets.

### DD4. Offline storage, durable sends and pending edits

**Engine.** Use **SQLite with SQLCipher whole-file encryption on all three platforms**: SQLCipher's C API on Linux, GRDB built against SQLCipher on macOS, `Microsoft.Data.Sqlite.Core` with a SQLCipher provider on Windows.
- *Rejected: row-level AEAD in application code.* The first draft specified it. It leaves schema and index metadata readable, and it is hand-written cryptographic plumbing where a maintained implementation exists (DD8).
- *Rejected: LMDB / nostrc's `nostrdb`.* It fits Nostr event ingestion, not transactional snapshots plus an outbox, and v4 cache data is not Nostr events.
- Use one serial database writer off the UI thread and return immutable projections to the UI owner.
- Enable foreign keys, WAL and durable commits for outbox transitions.
- SQLCipher carries its own SQLite. Pin a minimum SQLCipher release in W6.1. External research reported a SQLite WAL-reset fix released in 2026; confirm it against the release notes and pin the first SQLCipher release whose SQLite contains it.
- At open, check `sqlite_version()` and `PRAGMA cipher_version`. Refuse to open the store on an older library, or when the cipher is absent: a plain SQLite build ignores the key silently and would write plaintext.
- Bundle SQLCipher on macOS and Windows. On Linux, use the distribution's SQLCipher when it meets the minimum and a pinned Meson wrap otherwise.
- Packaging to settle in W6.1: GRDB's supported route to SQLCipher under SwiftPM, and a maintained SQLCipher provider for `Microsoft.Data.Sqlite`. The community `bundle_e_sqlcipher` package was reported as last published in March 2025.
- Keep temporary storage in memory, so no temporary data reaches disk outside the encrypted file.

**Namespace.** Store per binding and authenticated identity; never key by endpoint, display name or a selected `users.list` row. The namespace is `(profile ID, credential ref, actual gateway device ID, role)`.
- Persist no grants.
- Opening a namespace requires an unlocked OS vault and a prior successful authenticated cache initialization.
- An explicit profile removal, a device replacement, an authoritative revocation or an identity mismatch closes and purges that cache and stops its sends. An ordinary transport failure does not.
- Offline views cannot reflect a revocation the app has not learned about yet. State that tradeoff in the storage notice.

**Enablement.** Offline storage is a per-binding setting, presented with its notice during pairing. It is preselected on only for the desktop-managed local instance, identified by the service association in app-local metadata. Every other profile, including other `local` profiles, gets an explicit, unselected choice: `local` means loopback, not a daemon owned by the same OS user. The daemon can still forbid it per session (see cache policy below).

**Schema v1**, versioned separately from profiles. One database per namespace; `PRAGMA user_version = 1`.
- SQLCipher encrypts the whole database file, its WAL and its journal. Columns inside hold ordinary values.
- Generate an independent random database key per namespace and hold it in Keychain, Secret Service, or Windows DPAPI current-user protected storage. Pass it to SQLCipher as a raw key, not a passphrase.
- Use random row IDs.
- No plaintext FTS index outside the database, no temporary exports and no per-message logs.
- Use a private directory and exclude the cache from backups where the OS supports it.

| Table | Fields and rules |
|---|---|
| `snapshot` | `kind` enum `sessions \| history \| tasks \| config \| configSchema \| agents`; `lookup` text; `row_id` UUID; `body` JSON; `fetched_ms`; `last_read_ms`; unique `(kind, lookup)`. The body holds the source selector, the normalized projection and an optional checkpoint. No row means never fetched, not an authoritative empty result. |
| `outbox` | Monotonic integer `ordinal`; UUID `message_id`, unique; `session_lookup`; `body` JSON holding the exact normalized session key, the agent selection if any, and the text; `state` enum `queued \| sending \| acknowledged \| failed \| ambiguous`, default `queued`; `created_ms`; `updated_ms`; nullable `receipt`; nullable stable `failure_code`. State changes are transactional and checked against the expected prior state. |
| `pending_edit` | `row_id` UUID; `kind` enum `config \| task`; `target_lookup` (the binding's config document for `config`, the task ID for `task`), unique with `kind`, so a target has at most one row and later edits merge into it; `body` JSON; `state` enum `draft \| submitting \| applied \| conflict \| failed`, default `draft`; `created_ms`; `updated_ms`; nullable stable `failure_code`. A config body holds `{baseHash, originals, changes:[{path,value}]}`; a task body holds `{task_id, expected_revision, originals, changes}`. Paths the typed schema marks `sensitive` are never stored. |
| `local_pref` | `key` string primary key; `value`. Holds the selected section, drafts only if separately enabled, visual task ordering, and per-session reading position. No command payloads or credentials. |

**Retention.**
- Keep up to 500 authoritative messages per cached session, 100 recent sessions, 500 tasks, one allowlisted redacted config projection, one config schema and one agent catalog per binding.
- Evict snapshots after 30 days or at 100 MiB per binding, oldest read first.
- Keep at most 100 unresolved text rows per binding, 16 KiB UTF-8 per row, and never silently evict them.
- Remove acknowledged payloads after transcript reconciliation; expire their local receipts after seven days.
- Failed and ambiguous outbox rows, and pending edits in `draft`, `conflict` or `failed`, remain until the user dismisses them.

**What may be cached.** Display-safe fields only. Never cache approvals or questions, reasoning or tool output, secret values or references, auth URLs, artifacts, attachment bytes, or incognito transcripts and drafts.
- **Cache policy (new).** Transcripts and durable sends require a positive server cache-policy decision, projected per session by `chat.history` and the session list (W4.3). An unknown policy means online-only. Incognito sessions are never cacheable.
- Disk-full or vault failure disables new durable queueing and preserves the composer; expose an explicit online-only send where the daemon supports it.
- Do not silently overwrite unreadable databases or reset keys.

**Snapshot flow.**
- Load local projections labelled **Saved / Offline**, then subscribe and buffer before reading current data.
- Sessions, tasks and config use authoritative bounded snapshots with event-driven invalidation: one in-flight read plus one dirty bit per query. No generic feed or timestamp watermark is needed.
- For history, use `cursor` / `knownState` only with a matching checkpoint and when `chatHistoryDelta` is advertised. Append only on `kind: "delta"`; replace on full or legacy results.
- Keep backward pages separate from the latest checkpoint. Reset on a stale `olderCursor`, deletion, branch change or access loss.
- Reconcile per message and run identity, never by text. Never persist a live preview as transcript.
- On subscription overflow, discard that subscription generation, then resubscribe and reload. An auth or trust failure needs explicit recovery.

**New local-turn wire surface.** This is not an alias for `chat.send`.

| Method | Contract |
|---|---|
| `chat.submit` (new) | `{sessionKey, clientMessageId, text, agentId?}` → `{clientMessageId, sessionKey, state, runId?}`. `clientMessageId` is a lowercase UUID. `state` is `accepted`, `rejected` or `unknown`. `accepted` requires a daemon-assigned run ID and means admitted, not completed. `rejected` is definitive and includes a stable reason, including `session_not_found` and `agent_mismatch`. `agentId` is an assertion, not a selector: the session's active agent decides the runtime, and a different `agentId` is rejected. `unknown` means a claim exists without definitive evidence of admission. |
| `chat.submitStatus` (new) | `{clientMessageId}` → the same receipt, or `{clientMessageId, state: "notFound"}`. Read-only, authenticated and owner-bound. `notFound` is not permission to resend an ambiguous mutation. |

- Scopes: operator write for submit, operator read for status, plus the current session ACL in both.
- Require an authenticated paired subject. Bind receipts to the **stable paired subject**, the method and the message ID.
- Store a canonical normalized request digest, so reuse of an ID with different text, target or agent yields a conflict.
- Authorize before returning any receipt.
- Do not accept inline attachments on this method.
- Route through the same `agent` session and turn admission logic after all policy checks, not through `dmBus`. The existing handler resolves the agent from the session and ignores a requested one, and it runs an unknown session on a stateless path with no transcript (`cmd/metiqd/control_rpc_agents.go:47-60,98-107`). `chat.submit` rejects an unknown session and never takes that branch.
- If the target session does not exist, use the verified native new-session path online before enabling the durable composer. Disconnected sends go to already known, cache-eligible sessions only.

**Daemon receipt durability.** Add a daemon-local durable receipt store under the locked state directory (new `internal/gateway/chatsubmit/store.go`), with unique `(subject, message_id)`, target and digest, assigned run ID, state, safe reason and timestamps.
- Establish the durable `claimed` record **before** calling anything that can launch the turn. The claim assigns the run ID and passes it into `launchManagedRun`. Today run IDs are `run-<UnixNano>` values created in the handler and held only in the in-memory job table (`cmd/metiqd/control_rpc_agents.go:90-91`), which leaves nothing durable to reconcile against.
- Commit `accepted` at the verified admission boundary.
- Persist a definitive rejection only if no run could have started.
- A concurrent duplicate returns the existing receipt; it never launches.
- On a crash after claim, reconcile only with positive durable evidence, such as the same run ID in admission or transcript records. Otherwise return `unknown`. Do not recover by re-launching.
- Keep claims for the lifetime of the state directory. No TTL may silently re-enable duplicate admission. A settled claim shrinks to a tombstone of `(subject, message_id, digest, state, run_id)`.
- Use a bounded per-principal quota on unresolved claims, and fail closed if the store cannot commit.
- This provides at-most-one launch per retained claim, not exactly-once execution across a crash.
- Publish the client message correlation with the durable user transcript entry, so an accepted bubble can reconcile even if its reply was lost.

**Outbox transitions (client).**
- Enqueue and show **Queued** only after the local commit; clear the draft only then.
- Drain eligible rows FIFO for the active authenticated binding, at most one send in flight per binding, after subscribe and the initial authorization and session reconciliation.
- Wait for the current target run to leave the busy state before submitting the next row for that session. Use the terminal push plus a history refresh, or a successful reconnect snapshot. Never use a completion timer.
- Commit `sending` before crossing the wire.
- A valid accepted receipt becomes `acknowledged`. A definitive validation or ACL rejection becomes `failed`. A send that might have reached the server but lacks a definitive reply becomes `ambiguous`.
- A `sending` row found after an app restart becomes `ambiguous`.
- Only a transport result that proves the frame was **not written** can return a row to `queued`.
- Reconcile ambiguous rows by `chat.submitStatus` and positive transcript identity, on reconnect and on explicit Refresh.
- An unresolved row blocks later rows for that session until it is resolved or dismissed. It does not block other sessions.
- Offer **Dismiss** and **Copy to Draft** with an explicit duplicate warning. Sending that draft is a new user action with a new ID. Never replay the original.
- Editing or cancelling is permitted only before dispatch.
- Before the app requests a daemon restart (DD5), it pauses the drain and waits for the in-flight row to settle. A restart the app did not request can still interrupt a send; that row becomes `ambiguous` and follows the rule above.

**Pending edits (client).** Configuration field edits and task edits can be composed while disconnected.
- Pending edits require offline storage to be enabled for the binding. Without it, editors are online-only.
- Offline forms render from the cached `configSchema` and `agents` snapshots. A field with no cached schema entry is not editable offline.
- Saving an edit offline writes, or merges into, the single `pending_edit` row for that target, in `draft`, and shows it as **Pending** beside the field or task. Nothing is sent.
- On reconnect, after subscribe and a fresh read, the app shows a review prompt listing pending edits. It never applies them without a user action.
- Submission uses the conditional writes that already carry a base: `config.desktopPatch` with `baseHash`, and `tasks.update` with `expected_revision`. If the base moved, the row becomes `conflict` and enters the DD5 conflict flow. A binding has one config row, so all of its pending config edits go out as **one** `config.desktopPatch`.
- A field whose schema entry has since become managed, sensitive or absent moves the row to `failed` with code `schema_changed`, naming the field, so the user can drop it and resubmit the rest.
- An indeterminate submit triggers a fresh read. If every touched field now equals the drafted value, mark the row `applied`; otherwise mark it `conflict`. A field assignment is idempotent, so this needs no receipt store.
- Secrets, approvals, questions, abort, attachments, targeted steering, installs, deletions and service actions stay online-only.

### DD5. Daemon contract changes and management behaviour

| Work | Decision and insertion point |
|---|---|
| Typed config | **Required.** Add `config.desktopSchema {}` and `config.desktopGet {}` (new) in `internal/gateway/methods/config_schema.go`, `schema_config.go`, the method constants and registry, and `handleConfigRPC` (`cmd/metiqd/control_rpc_config.go:196`). The schema returns `schemaVersion: 1` and ordered `fields`: `{path, label, group, type, default?, enum?, nullable, sensitive, restart, editable}`. Types are `bool \| string \| integer \| number \| enum \| stringList`. Managed fields force `editable: false`. Publish an entry only when it has a verified setter, type, effective default and restart classification. Groups are Providers, Models, DM Policy and Runtime; named domain resources have their own typed editors. `desktopGet` returns `{values, baseHash}` using the same normalized config and hash calculation as commit, with an allowlisted field projection and presence-only indicators for sensitive fields. Do not project arbitrary `extra`, provider extras, hook tokens or channel config blobs: the current `Redact` implementation does not establish the safety of every typed nested map. |
| Safe config write | **Required.** Add `config.desktopPatch {baseHash, changes}` (new), where `changes` is a bounded, non-empty array of exact `{path, value}` pairs with distinct paths and values that match the registry. Require the hash. Reject sensitive, unknown and managed paths, redaction markers, and replacement of whole sections. Apply through `ApplyConfigSet` inside one `commitRuntimeConfigMutation`; use `SkipIfUnchanged`; return `{ok, hash, restart_pending}`. Take a `restart` field, `"defer" \| "schedule"`: every commit path today queues a restart itself when one is needed (§2.3), so `schedule` keeps that behaviour, and `defer` persists the change, reports `restart_pending: true` and queues nothing. Desktop always sends `defer`. Legacy writers keep scheduling. Validate the base before building the mutation on this path; preserve legacy behaviour elsewhere. Extend the existing `config.updated` publisher so successful live changes are signalled consistently, with no config values in the payload. Use the reloader's existing publish path where it applies, not a second parallel broadcast. Reads require authenticated operator read; patch requires admin and the existing control ACL. |
| Secret and domain edits | Use `secrets.store.list/set/delete` for write-only credential entry and presence. Select a secret reference only where the adapter supports one. Audit provider, channel and MCP writers for reference support, and add a narrow credential setter or adapter reference integration where needed. Never write a redacted object back. No `secrets.resolve` UI. Treat multi-step credential and config changes as ordered operations, not atomic ones: if the secret write succeeds and the config write fails, show an unassociated credential and allow explicit cleanup. |
| DM idempotency | **Avoidable for this release.** The durable outbox is for local sessions only. Leave `chat.send` and `sessions.send` online-only, and never retry an ambiguous DM. If queued external DMs are added later, they need a separate durable publish identity and receipt contract at the DM dispatch boundary; decoding `idempotency_key` is insufficient. |
| General change feed | **Avoidable.** Use `sessions.changed`, `task`, `config.updated`, `board.changed`, `task.suggestion` and authoritative reads. Do not use frame sequences or timestamp filters as durable cursors. Ensure every durable task create, update, cancel and resume commit invalidates the affected query views through `task`, without broadcasting unauthorized task content. Subagent delivery retry and dismiss keep their distinct semantics. |
| Tasks and plans | **Required.** Add `tasks.update {task_id, expected_revision, changes}` (new) for editable, non-running tasks. A bounded strict `changes` object allows only `title`, `instructions`, `priority`, `assigned_agent` and `dependencies`. Add an optional `revision` to `TaskSpec`, reading a missing value as 1; create starts at 1, and every task-spec and transition writer advances it through the service and store under the same task mutation serialization. Reject a stale revision, an active or non-editable state, non-existent dependencies, an unknown agent, and cycles, checking the proposed graph under the mutation guard. Never let it change status, authority, run IDs or verification. Return the authoritative updated task. Add read-only `plans.get {plan_id}` (new) returning the stored `PlanSpec` and the current approval projection, with the same resource authorization as the related tasks. Reuse existing `tasks.resume` decisions only where they are linked to a real pending approval. **Avoid** a daemon reorder method for visual ordering: store local ordered IDs per filtered board, append new IDs in daemon order, discard removed IDs, and never derive execution priority from drag and drop. Defer plan DAG editing and auto-execution. |
| Channel health | **Required for live state.** Publish `channels.status.changed` (new) after actual channel lifecycle and health transitions in the channel manager, through `internal/gateway/ws/event_bus.go`. The payload is a minimal invalidation with no account secrets or health text. Gate delivery at the same permission boundary as `channels.status`. Clients re-read on notification or explicit Refresh. Against older daemons, refresh on entry or manually. |
| Setup provider check and doctor | **Required.** Implement the DD3 verification. Add `diagnostics.doctor {}` (new) for an authenticated admin, factoring the read-only checks out of the CLI doctor into a reusable Go package (new `internal/diagnostics/doctor.go`) with an explicit dependency on the running bootstrap and config. Return `{checks: [{id, status, message}]}` with `pass \| warn \| fail \| unavailable` and sanitized summaries only. No repair, no commands, no raw config, and no network probes hidden behind a status read. |
| Roles and tenancy | **Required, opt-in per daemon.** Add an explicit `control.enforce_user_roles` setting (new), default `false`. When enabled, validate configured `gateway.roles` as named scope ceilings. On authenticated paired operator admission, resolve `users.*` by authenticated subject, intersect the credential grant with the ceiling, and return the effective result in `hello-ok`. Apply the intersection to privileges including sanctioned scope implications. A missing role or malformed mapping must never mean unrestricted access. Preserve owner recovery through the existing explicitly authorized local management path, and require a verified owner recovery route before enforcement can be enabled. Re-evaluate on role or config change: close affected WebSocket generations, and check the current policy at request and private-event admission, so stale sockets cannot keep using a revoked grant. A subject is one authenticated paired device identity, mapped to one `users.*` row as today; linking several devices to one user is not designed here (Open Question 4). Leave node admission separate. Do not alter non-WebSocket ACLs or describe them as role-filtered unless they are explicitly brought under the same resolver. |

**Config conflict flow.**
- A settings editor holds its original field values and base hash, plus only the changed fields.
- A `config.updated` event marks the editor stale and fetches a fresh projection without overwriting the draft.
- Compare the touched fields with their original values. Disjoint changes let the user review a rebased patch. Overlapping changes require a field-by-field choice between keep-current and use-draft.
- Save with the latest reviewed hash. A second conflict repeats the flow; it never retries silently.
- An indeterminate save gets a fresh read rather than a success banner.
- Desktop saves send `restart: "defer"`. When a result reports `restart_pending`, show a persistent **Restart Daemon** action. It calls `gateway.restart.preflight`, shows the in-flight runs and active sessions, pauses the outbox drain, and only then calls `gateway.restart.request`.
- A successful operation refreshes only its corresponding resources and their affected dependencies.

**Tenancy UX.**
- The daemon picker changes the binding.
- The signed-in user badge reflects `users.self` and the actual grant.
- Admin user management uses `users.list` and `users.setRole`, without impersonation.
- The agent picker filters the catalog and supplies an explicit agent when creating a session (`sessions.create` or `agents.assign`, payloads frozen in W1.1). It never retargets an existing session.
- Existing session ownership and visibility rules remain server-enforced.
- Hard separation of sessions, secrets, memory, tools and execution between mutually untrusted users requires distinct daemons and state homes. The UI says so where users are managed.
- Do not expose a "switch user" control that only repaints labels while using the same principal.

### DD6. Native feature behaviour

Each page has explicit `unsupported`, `denied`, `loading`, `empty`, `saved`, `ready` and `failed` states as applicable. A capability is usable only when its exact method and event set and the effective permissions are present; server denials win. Older v4 daemons keep the existing online experience. There is no raw "call arbitrary method" editor.

| Surface | Native UI and daemon wiring |
|---|---|
| Chat | Virtualized timeline; backward paging preserves the scroll anchor; scrolling away pauses follow-latest. Continue the v4 `chat` append and replace rules and the first-terminal rule. Render `tool.start/progress/result/error` as keyed expandable cards. Optional reasoning is collapsed by default, ephemeral, and shown only if the server advertises and authorizes correlated `thinking.delta`. Never infer a tool's action or result from status text. Use `chat.history` for `inFlightRun`, pending inputs and persisted activity. For active runs, use a verified `sessions.steerTarget` / `chat.steerNow` contract with the observed run identity and server-side stale-target rejection; do not fall back to `sessions.steer`, which can start a new run. Keep stop explicit and session-scoped. Use `agents.list`, `models.list` and the supported session create and patch fields for agent, model and thinking controls; do not silently apply selectors to another run. Validate attachments against the existing `agent` attachment and payload limits, read selected files off the UI thread, and send online only; do not queue file paths. Use `artifacts.list/get/download` for authorized downloads with a native save dialog. |
| Approvals and questions | Preserve subscribe, list-and-invalidate, current-row checks and explicit decisions. Add plugin approval (`plugin.approval.*`) and the supported `operator.input.*` inbox cards behind separate capabilities; never concatenate approval domains by unqualified ID. Secure prompts use native secure fields; do not cache answers. Unknown kinds render as unavailable. Notification actions navigate and reload; they never authorize. |
| Tasks and routines | Use `tasks.list/get/create/update/cancel/resume/doctor/trace`, `plans.get`, `taskSuggestions.list/accept/dismiss`, and `board.get/update` for actual session widgets. Present dependencies, attempts and task authority as daemon-supplied values. Subagent delivery recovery uses `tasks.retry/dismiss`; label the duplicate risk, and do not present delivery retry as a new execution. Routines use `cron.list/get/status/runs/history/add/update/remove/run`; manual Run and destructive removal require explicit user action; refresh after `cron.tick` and `cron.result`. Never run a routine to test its form. |
| Settings and connections | **Providers and models:** the safe config projection, `models.list/authStatus/probe/authLogout`. **DM policy:** typed fields, and sender decisions through `channels.pairing.list/approve/dismiss`. **Channels:** `channels.list/status/start/stop/logout/join/leave` where supported, plus the explicit WhatsApp QR and pairing-code flows; no generic OAuth inference. **Plugins:** `plugins.list/inspect/uiDescriptors/search/install/update/uninstall/setEnabled/refresh`; render descriptor metadata, bound data and declared actions as native cards. Contributed HTML (board `html` widgets and MCP app views) runs only inside the DD8 web component, from phase 9; plugin code is never loaded into the app process. **Skills:** `skills.status/search/detail/securityVerdicts/skillCard/install/update` and the supported upload begin, chunk and commit. **MCP:** `mcp.list/get/test/put/remove/reconnect/authStatus`, and explicit auth start, refresh and clear; open authorization URLs only through validated native browser launch. **Agents:** `agents.list/create/update/delete/assign/unassign` and supported file reads and writes; no secret path guessing. **Environments:** `environments.list/status/create/destroy`. **Devices and nodes:** device pairing, rename, remove and token controls, and node list, describe and pairing controls; do not advertise platform capture capabilities without an implemented, consent-checked adapter. Confirm destructive operations, display permission errors, and re-read instead of repeating uncertain writes. |

For RPCs whose payloads were not read for this plan, freeze their **existing** strict request and consumed response fields in fixtures from the actual handlers before exposing a control (W1.1). Unsupported subfeatures stay visible as unavailable only where that explains a missing capability. Do not add speculative request fields or general automation controls, and do not change the execution-policy boundary. The only shell surface is the terminal of DD9, which uses the daemon's existing admin-gated `terminal.*` methods.

### DD7. Platform integration, delivery and parity

**OS integration.**
- The application owner publishes sanitized status summaries. Icon states are disconnected, connecting, ready, active and attention, with current-daemon or multi-daemon counts, never transcript content.
- Menus expose Open, Quick Entry, recent sessions, inbox, local service status and Quit.
- macOS uses `MenuBarExtra` and `UNUserNotificationCenter`. Linux uses the optional StatusNotifierItem helper, `GNotification` and the background portal. Windows uses `Shell_NotifyIcon` with re-registration after an Explorer restart, `AppNotificationManager`, and a packaged `StartupTask`.
- Notification actions are **Open Session** and **Review Request**. They carry only a route reference, never a decision or secret.
- Restore an ordinary window when tray support is absent.

**Quick Entry.** Register an opt-in, configurable global shortcut: native hotkey registration on macOS, the GlobalShortcuts portal on Linux when available, `RegisterHotKey` on Windows. A conflict or denial leaves an in-app shortcut and a menu command. Quick Entry opens an unsent draft scoped to a named daemon and agent.

**Deep links.** Register `metiq://open` with strictly parsed profile plus section and resource selectors, percent-decoded once, carrying no secrets and no mutation actions. Unknown profiles and routes fail to a neutral screen. A cold-start deep link waits for profile load and current authorization. It never pairs, sends, restarts, or selects an arbitrary endpoint.

**Delivery (extends Dec-D10).**
- Windows ships a signed MSIX plus matching signed CLI and daemon helpers. Install the helpers to a verified, stable per-user location before registering a task; never point the task into a versioned MSIX directory.
- macOS uses signed and notarized nested helpers and Sparkle.
- Linux native packages depend on the matching `metiq` package and update through the package manager.
- Reuse the December signed-manifest and atomic-generation work (`swarmstr-j62i.50`, `.51`) rather than writing app-specific downloaders. `update.Checker` remains advisory, never install authority.
- Stage the binary pair as one verified generation, retain one previous pair, preserve bootstrap, config and data, and roll back only after checking state compatibility.
- Verify installed helper ownership and signature before every privileged lifecycle operation.
- Do not update remote daemons from the GUI.
- The default release identity is `chebizarro/swarmstr`, contingent on verified repository, tag and signing authority (`swarmstr-j62i.49`). Without it, produce internal test artifacts only.
- Pin protocol `[4,4]`. Generate the release minimum daemon version from the first qualified same-release build, keep an explicit tested prior-version baseline for existing installations, and gate feature availability by advertised capabilities as well as protocol. No silent downgrade.

**Parity source.** Add `docs/protocols/schema/gateway-v4/desktop-features.json` (new): stable feature and route ID, required method and event sets, grant predicate, request and result `$defs`, offline mode, minimum qualified daemon build, and platform exception.
- Daemon method descriptors remain the authority for method admission.
- Generate native method and event identifiers, request validation tables, feature availability tables, and the human-readable feature matrix. Validate registry references against daemon registration and the curated schema in CI.
- Do not generate views, roles, secrets handling, transports or reducers.
- Land each new contract with server encoder and decoder tests, scripted traces, and Go, C, Swift and C# checks. Maintain a real-daemon gate and a separate previous-version gate.
- App-state fixtures exercise windows, namespace fences and offline behaviour in addition to sockets.

### DD8. Component sourcing and embedded web content

**Sourcing order.** Every UI row works down this list and stops at the first step that meets the requirement well.

1. A control of the platform toolkit: GTK4 and libadwaita, SwiftUI and AppKit, WinUI 3.
2. A maintained native library for that toolkit. On Linux this includes nostrc's widgets and the GNOME platform libraries.
3. A composition of existing native controls.

**When the first three steps fall short.** If nothing fits, or the only fit is substandard, deprecated, unmaintained or prerelease, the row does not default to a web view or settle for the weak widget. It weighs these options against each other:
- **Extract** a working implementation from another application whose licence allows it.
- **Reimplement** a proven design natively for the toolkit.
- **Write** a new component.
- **Adopt** the weak native option, pinned behind an app-owned interface.
- **Embed** an isolated web view component, under the rules below.

The comparison covers platform fidelity (accessibility, input, theming), security surface, long-term maintenance, size, effort, and the value of the result to other applications. A web view wins only for content that is web by nature, or where the comparison shows a native implementation is not worth its cost and says why.

**The evaluation record.**
- Any outcome other than steps 1 to 3 needs a recorded **component evaluation** in the row's Beads issue. It lists the candidates examined, each with version, licence, last release and accessibility support, the options weighed, and the reason for the choice. A row without one does not pass review.
- The evaluation is an investigation, not a search of names. Read the candidate's API against the exact need, build a spike where the fit is unclear, and check how each target distribution packages it.
- Start from the shortlist at the end of this decision. It was gathered on 2026-12-24 from package pages and documentation, not from builds, so each row confirms versions and maintenance for itself.
- A choice is per platform. One platform using a web component for a feature does not license the others to.
- Record every such choice in `desktop-features.json` under the platform exception field, with the evaluation's issue ID, so it is revisited when a better option appears.

**Where new components live.** A component that is extracted, reimplemented or newly written is never buried in the app's source tree.
- A Nostr-facing component, or a GTK or GObject component that other nostrc applications could use, goes upstream into nostrc: `nostr-gtk` for widgets, `nostr-gobject` for non-visual GObject services, the core libraries for primitives. It follows nostrc's conventions and is submitted there. Metiq consumes it through the pinned nostrc commit (Dec-D5).
- Everything else is a self-contained package: a Meson subproject under `apps/linux/subprojects/`, a Swift package under `apps/macos/Packages/`, or a class library with a NuGet package under `apps/windows/Packages/`. A repository of its own is also acceptable.
- A package has no dependency on metiq types, and has its own tests, example, licence and README. Its API is shaped for general use, so that it can be offered to the upstream toolkit or its community when it proves useful.
- App code uses a package only through its public API.
- An extraction keeps the source's licence and attribution and records the source commit.
- The component's Beads issue names its destination. Once the component is stable, a follow-up issue tracks offering it upstream.
- Components this is known to apply to today: a GTK Markdown view (extend the `nostr-gtk` renderers), GTK charts, a diff view on each platform, a node-link graph on GTK and WinUI, a Windows terminal control, and a wake-word wrapper.

**Web view rule.** The embedded web view is a component, never the application.
- Always native: the window shell and navigation, the chat timeline and composer, approvals and questions, settings, tasks and routines, onboarding, the status item and menus, notifications, and every dialog.
- Never load the daemon's Control UI (`internal/webui`) in a web view as a substitute for a native page.
- A web view component is allowed for content that is web by nature: HTML canvases, board `html` widgets, MCP app views, static HTML from `sessions.files.preview`, and HTML artifacts.
- For a feature that is not web by nature, a web view component is one of the options weighed above, never the default. Two such features are known today: a side-by-side diff view, and an interactive node-link graph on GTK and WinUI.
- The Windows terminal is excluded by decision. It has no web view fallback and waits for a native control.
- Engines: WebKitGTK 6.0 (`webkitgtk-6.0`, not the GTK 3 `webkit2gtk-4.1`), `WKWebView`, and WebView2 on the Evergreen runtime.
- Each engine is an optional dependency. Without it the app runs and the affected surfaces show as unavailable. Linux makes it a Meson feature; Windows detects the runtime at start.

**Isolation rules for every web view component.**
- No gateway credential enters a web view: no bearer, device token or setup code in a URL, header, cookie, storage or injected script. The native side makes every gateway call.
- Each view uses an ephemeral data store of its own: an ephemeral `WebKitNetworkSession`, `WKWebsiteDataStore.nonPersistent()`, or a WebView2 profile created for the view and deleted with it. Confirm the WebView2 profile hooks on the pinned WinUI control before relying on them.
- Content comes from an app-registered custom scheme handler or a loaded string, with a restrictive CSP. The one exception is a board `html` frame, which loads the daemon's ticketed `/__metiq__/board/` URL so that the daemon's own CSP and ticket checks apply.
- Main-frame navigation away from the content origin is cancelled. Links open in the system browser after validation. New windows, downloads, and camera, microphone, geolocation and clipboard-read permissions are denied.
- Network access is denied by default and opened only for origins the daemon grants for that view.
- Scripts run only where the content kind needs them: board frames and MCP apps. Static previews load with scripts disabled. HTML canvases follow the Web UI's script-disabled policy until the daemon declares otherwise.
- Each view has one named script message channel, with origin and frame checks, a strict message schema and an allow-list of verbs. Each verb maps to a manifest feature and is authorized on the native side against the current grant. There is no generic "call a method" verb.
- The component is reachable by keyboard and screen reader, does not trap focus, and does not take focus when its content updates.
- Tests on all three platforms: `WebComponentCannotReadCredentials`, `WebComponentNavigationLocked`, `WebComponentNetworkDeniedByDefault`, `WebBridgeRejectsUnknownVerb`.

**Component shortlist.** The starting point for the evaluations, not their result.

| Need | Linux (GTK4) | macOS | Windows (WinUI 3) |
|---|---|---|---|
| Terminal fed by a remote byte stream | VTE for GTK4 (`vte-2.91-gtk4`): `vte_terminal_feed` for output, the `commit` signal for input. | SwiftTerm `TerminalView` with `TerminalViewDelegate`, not `LocalProcessTerminalView`. | No supported native control. Candidates: extracting the Windows Terminal control (MIT) into a self-contained package, and `EasyWindowsTerminalControl.WinUI`, an unofficial beta built on ConPTY that must be shown to work without a local process. No web view fallback. |
| Web view component | WebKitGTK 6.0 | `WKWebView` | WebView2 |
| Markdown with streaming and code blocks | nostrc `nostr-gtk-1.0` renderers first; otherwise `GtkTextView` driven by MD4C or cmark. No maintained GTK4 Markdown widget was found. | Textual; `AttributedString` for inline runs. | `MarkdownTextBlock` from Community Toolkit Labs, which is experimental. |
| Source view with syntax highlighting | GtkSourceView 5 | CodeEditSourceEditor, or STTextView with Tree-sitter | WinUIEdit (Scintilla; prerelease) |
| Unified diff | GtkSourceView 5 with line tags | The chosen source view with line decorations | WinUIEdit with line markers |
| Audio capture, echo cancellation, playback | GStreamer on PipeWire, with `webrtcdsp` and `webrtcechoprobe` | `AVAudioEngine` with voice processing enabled | AudioGraph or WASAPI, with `IAcousticEchoCancellationControl` where the endpoint supports it |
| On-device wake word (required on every platform) | sherpa-onnx keyword spotting; check model licences | Apple Speech where on-device recognition is available for the locale; `SpeechAnalyzer` needs macOS 26; otherwise sherpa-onnx | sherpa-onnx; `Windows.Media.SpeechRecognition` is not guaranteed offline |
| Node-link graph | Graphviz `libgvc` for layout, drawn with `GtkSnapshot` | Grape (confirm licence and release), or SwiftUI `Canvas` | MSAGL for layout, drawn with Win2D |
| Charts | None in GTK or libadwaita. Small bar and line charts drawn with `GtkSnapshot`, by evaluation. | Swift Charts | LiveCharts2 for WinUI |
| Reorderable lists and boards | `GtkListView` with `GtkDragSource` and `GtkDropTarget` | SwiftUI `draggable`, `dropDestination` and `onMove` | `ListView` with `CanReorderItems` and drag between lists |
| QR display and scan | libqrencode; ZBar with portal camera access; nostrc's Grotto QR sheets as a pattern | Core Image `CIQRCodeGenerator`; Vision with AVFoundation | QRCoder or ZXing.Net; `MediaCapture` |
| Global shortcut | GlobalShortcuts portal, probed at run time | `NSPanel` with the KeyboardShortcuts package, or `RegisterEventHotKey` | `RegisterHotKey` |
| Local database (decided, DD4) | SQLCipher's C API | GRDB built against SQLCipher | `Microsoft.Data.Sqlite.Core` with a SQLCipher provider |

- No platform has a turnkey native side-by-side diff control. Paired source views, or Monaco's diff editor in a web component, are the candidates for that view.
- Excluded on licence: openWakeWord's bundled models (CC BY-NC-SA) and Porcupine (a proprietary access key).

### DD9. Voice, terminal, review, web content and memory (phases 9 and 10)

These surfaces use daemon methods that exist today (§2.3). Six additive contract changes close the gaps that stop a native client from using them correctly. The Web UI keeps its current calls.

**Daemon contract additions.**

| Work | Decision and insertion point |
|---|---|
| Terminal byte stream | `terminal.open` and `terminal.attach` accept an optional `encoding: "base64"` (new). With it, `terminal.data` carries `dataBase64` and a byte `offset` in place of `data` and `seq`, and `attach` returns `bufferBase64` with its ending byte offset. Without it, behaviour is unchanged. Insertion: the pump and `Attach` in `internal/gateway/terminal/manager.go`, and the DTOs in `internal/gateway/methods/schema_terminal.go`. |
| Terminal survives a reconnect | `terminal.open` accepts an optional `detachOnDisconnect: true` (new). The owner's disconnect then leaves the session running and unowned, still counted against the 12-session cap, until a client attaches or closes it, the shell exits, or the daemon stops. `terminal.list` reports it as detached. Attach rules are unchanged. No timer ends a detached session. Insertion: `Manager.DropConnection` and `Manager.Attach`. |
| Talk relay | Wire the realtime and transcription registries into `talk.catalog`. Add `inputAudio` and `outputAudio` descriptors `{encoding, sampleRateHz, channels}` (new) to the `talk.session.create` result, supplied by the provider bridge; a provider that cannot state its format is not offered to desktop clients. Make relay `endTurn` commit the provider's input, so push-to-talk can end a turn without depending on server voice detection. Insertion: `cmd/metiqd/control_rpc_talk.go`, `internal/gateway/talk/session.go`, and the bridges under `internal/realtimevoice/` and `internal/realtimestt/`. |
| Worktree status and diff | Add read-only `worktrees.status {id, cursor?}` and `worktrees.diff {id, base?, paths?, cursor?}` (new). Status returns branch, upstream, ahead and behind counts, and per-file state. Both results use `cursor` and `truncated` to page bounded sets of files. Diff returns per-file unified patches, bounded per file and per reply, with a cursor for the rest and a `truncated` flag; binary files are reported, not sent. Reuse the Git plumbing behind the `git_status` and `git_diff` tools (`internal/agent/toolbuiltin/system_git.go`). Resolve the directory from the managed worktree record only, never from a client-supplied path. Scope: operator read, plus whatever ownership check `worktrees.list` applies. No commit, merge, push or checkout method is added. |
| Memory browse and write | Add `memory.list {agentId?, scopes?, types?, tags?, limit?, cursor?}` (new, operator read), returning records in a stable order with a cursor, under the same private-memory, agent and session checks as `memory.get`. Add `memory.put {agentId?, id?, text, type?, scope?, subject?, tags?}` (new, operator admin), where `id` names the current version being edited. W9.5 depends on the atomic update path from MG1.3. The baseline client consumes lineage order and a current-version ID on edit; the fuller implemented shapes are in the gateway client contract. Content edits create a successor without rewriting the old text. Pin controls are deferred to W10.3. Provenance names the operator as author. |
| Canvas delete event | Emit `canvas.deleted {id}` (new) from the delete path in `cmd/metiqd/control_rpc_nodes.go`, gated like `canvas.get`. |

**Voice and talk.**
- Scope: a talk mode in the chat workspace and Quick Entry, push-to-talk, and read-aloud of a message through `talk.speak`. Realtime and transcription modes both run over `talk.session.*`.
- *Not used: `talk.client.*`.* A direct provider connection needs a native WebRTC stack on each platform and puts a provider secret in the client. The gateway relay works for local and remote daemons, with keys held by the daemon. Managed rooms have no production transport.
- The app captures and plays audio with the platform stack from the DD8 shortlist, with echo cancellation on. It converts to the `inputAudio` format the session declares and sends chunks of at most 32 KiB of raw audio, well under the 1 MiB message cap.
- Barge-in: on user speech or an explicit interrupt, the app flushes its own playback queue and calls `talk.session.cancelOutput`. The daemon does not flush client audio.
- Talk runs on a dedicated gateway connection per daemon context, so audio volume cannot overflow the operator connection's event queue. A dropped connection ends the talk session. The app says so and offers to start again; it does not resume silently.
- `talk.config` is read without `includeSecrets`. Provider and voice settings appear in Settings from the typed config projection, where their fields qualify (DD5).
- Microphone permission is requested at first use, with an explanation, not during onboarding. A denial leaves talk unavailable, with a link to the system setting. macOS ties permission grants to the signing identity, so talk is qualified on signed builds.
- Audio is never written to disk. Transcript text reaches the offline cache only as part of an ordinary session transcript, under the DD4 cache policy.
- Push-to-talk uses the W8.4 shortcut registration. Where a global shortcut is unavailable, it works while the window has focus.
- **Wake word** ships on all three platforms and is part of G9.
  - Detection runs on the device. No audio leaves the machine before the wake phrase, on any platform.
  - Use the platform recogniser where it guarantees on-device detection for the user's locale. Elsewhere use an on-device keyword spotter such as sherpa-onnx, wrapped in a self-contained package (DD8).
  - On detection the app calls `wake` with a voice source and opens talk mode.
  - It is off by default, shows a persistent indicator while listening, and stops while the screen is locked.

**Terminal.**
- Lives in `workspace`, with one tab per terminal session and a picker for the agent workspace it opens in.
- Uses a real terminal emulator widget: VTE on Linux, SwiftTerm on macOS.
- Windows has no web view fallback. Its evaluation weighs extracting the Windows Terminal control into a self-contained package against the unofficial control. Until a native control qualifies, the terminal is a recorded platform exception on Windows, and G9 closes without it.
- Output bytes decoded from `terminal.data` in `base64` encoding feed the widget in offset order. Input bytes from the widget go to `terminal.input`. Size changes go to `terminal.resize`, coalesced to the latest size.
- Against a daemon without the `base64` encoding, the terminal is unavailable rather than degraded: the string stream can corrupt output.
- Terminals run on a dedicated gateway connection per daemon context, so an output flood drops the terminal connection, not chat.
- After a reconnect, the app lists sessions, attaches to those it had open, and replays the buffer. A gap between the last offset it rendered and the start of the replay is shown as a marker.
- The shell is unconfined on the daemon host and needs the admin grant. The pane header states the host and user context, and the first open on a remote daemon asks for confirmation. Under role ceilings (DD5), a user without admin sees the section as unavailable.
- `terminal.upload` is offered as drag and drop, with a size check against the effective message limit and a visible confirmation of the target directory.
- Terminal content is never cached offline and never appears in a notification.

**Worktrees and review.**
- `workspace` lists managed worktrees with branch, base and status. An admin can create, remove, restore and garbage-collect, each with a confirmation; removal shows the daemon's snapshot result.
- The review pane shows `worktrees.status` and a unified diff from `worktrees.diff`, per file, highlighted by the platform source view. Large or truncated files say so and page on demand.
- For a session, a Changes tab lists `sessions.files.list` and opens file content through `sessions.files.get`. It is labelled as files the session touched, not as a Git diff, because the daemon does not link sessions to worktrees.
- The pane is read-only. It offers copy patch, save patch and reveal (`sessions.files.reveal`, admin). It has no commit, merge, push, revert or checkout action.
- A side-by-side view is added on a platform only if its DD8 evaluation selects a component. It is not a G9 requirement.

**Canvas and contributed web content.**
- `library` gains a Canvases tab, and a canvas can also open beside a chat. The list and detail refresh on `canvas.update` and `canvas.deleted`.
- `markdown` and `json` canvases render natively: the chat timeline's Markdown renderer, and a native tree or source view. `html` canvases render in the DD8 web component from a loaded string, with scripts disabled and no bridge.
- The app never uses the unmounted canvas file server (`internal/canvas/httphandler.go`).
- Board widgets, by kind:
  - `plugin` widgets are native cards built from descriptor metadata, bound data and declared actions.
  - `canvas-doc` widgets embed the canvas view.
  - `html` widgets load the daemon's ticketed frame URL in a web component. The native host implements the frame bridge that `internal/webui/src/js/surfaces.js` implements today: it verifies the sending frame and relays only ticket-scoped requests.
- MCP app views: `mcp.app.view` content loads in a web component with scripts enabled and network denied.
  - The native host implements the host side of the MCP Apps `postMessage` JSON-RPC bridge and maps its requests to the handle-scoped `mcp.app.*` methods.
  - A read-only view never reaches `callTool` or `updateModelContext`; the daemon rejects them as well.
  - A tool call that needs approval goes through the ordinary approval inbox.
  - No client hosts these views today. W9.1 fixes the bridge messages against the MCP Apps specification and one real server before W9.8 starts.
- Static HTML from `sessions.files.preview` and HTML artifacts open in a script-disabled web component. Every other artifact type keeps its native preview or save dialog.
- Web content is not cached offline.

**Memory.**
- `library` gains a Memory tab: search (`memory.search`), browse by scope, type and tag (`memory.list`), a detail view with provenance and the supersession chain, index health from `memory.status` and `doctor.memory.status`, and standing intents (`memory.intents.arm/cancel`).
- An admin can add a record and edit one. An edit writes a superseding record through `memory.put`; the old record stays in the chain.
- **Forget** calls `memory.forget` after a confirmation that names the record. It cannot be undone, and the dialog says so.
- The detail view lists the supersession chain. The node-link graph is phase 10.
- Memory text is not cached offline. The private-memory, agent and session checks stay with the daemon.
- `memory.compact` is not offered here. It compacts session context, not memory records.

**Memory graph (phase 10).** A graph editor needs a richer memory model than the daemon has.
- Today a record carries a subject, tags, a source reference, a validity window and supersession links (`internal/memory/record.go:88-115`). There are no other links between records and no entity nodes.
- The richer model is designed in a daemon plan of its own (W10.1), now written: `docs/plans/metiq-memory-graph-2026-12-24.md`. It changes several storage backends and the agent-side memory tools, which this plan did not map: `internal/memory/sqlite_unified.go`, `internal/memory/qdrant.go`, `internal/memory/hybrid.go`, `internal/memory/lancedb/`, file memory, curation and maintenance.
- This plan fixes what that design must deliver to the desktop:
  - Typed, directed links between records as stored data, from a small closed set of types, each with provenance. Supersession becomes one link type, without loss.
  - A decision on whether subjects and concept tags (`internal/memory/concept_tags.go`) become nodes.
  - Links created by agents, curation and maintenance as well as by operators, so the graph is not empty until someone draws it.
  - A bounded, paged graph read: a neighbourhood of a record, or a filtered subgraph, as nodes and edges.
  - Link create and remove methods for an admin, with the same supersede-not-rewrite discipline as `memory.put`.
  - A value-free invalidation event for memory changes.
  - Visibility: an edge is returned only when both of its endpoints are visible to the caller.
  - Additive wire changes, and migration in every backend.
- The graph editor (W10.2) draws that graph, filters by link type, scope and tag, opens a record's detail, and lets an admin add and remove links. Its component follows DD8: Grape or SwiftUI `Canvas` on macOS; on GTK and WinUI, where no native graph widget exists, the options are weighed and anything built ships as a package.
- **Browser on the graph contract (W10.3).** The phase 9 browser is built on `memory.list` and `memory.put` as W9.5 delivers them. Once the memory epic's gate has passed, the browser lists newest first with `order: "recent"` and reads again when `memory.changed` arrives; the detail view reads `RecordDetail` and the version history; and pinning changes in place, with no new version and no `previousId`. These wait in phase 10 so that phase 9 does not wait for the epic.
- **Adding a device for memory sync (W10.4).** The memory plan syncs one owner's memory between devices (`memory.sync.*` and the `memory.sync.pairing` event). The apps never act as a signer. Where the agent's key is in a signer, the desktop connects the device to it: the operator pastes a `bunker://` URI, or the app shows a `nostrconnect://` QR code for the signer to scan, and the app opens the signer's approval page when asked. Where the key is local to one daemon, the desktop offers an encrypted key copy: the source shows a QR code and then a six-digit code, the new device scans the QR code or takes a pasted URI, the operator confirms the code and types a passphrase on both. The app shows sync status and the list of key copies. It says plainly what removal means: a signer session is revoked in the signer and leaves the device with the text it had synced and no key; a key copy can only be undone by rotating the agent key. The QR renderer and scanner follow DD8.

### Amendments to earlier documents

| Document | Amendment |
|---|---|
| `docs/plans/metiq-parity-native-2026-12-17.md` | Supersede Dec-D7 (a native Windows GUI is now in scope). Extend Dec-D3 (admit `wss` alongside FIPS for full remote control; relay chat unchanged). Extend Dec-D8 (profile row persisted only after device token storage; remote profiles never see local trust options). Extend Dec-D10 (Windows MSIX and helpers; one managed local instance per OS user). Amend the installer rule that onboarding is only `metiq onboard` (Phase 8.4): the app is a second client of the same `setup.*` RPCs, still not an independent config writer. Amend Dec-D9 for macOS Nostr signing: custody is unchanged, and the protocol code moves to the library W5.7 qualifies. Retain Dec-D1, Dec-D2 and Dec-D5, and CLI setup compatibility. |
| `docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md` | Note that its rejection of a Tauri shell stands under DD8, and that its Swift library ranking is superseded by the W5.7 qualification record. |
| `AGENTS.md`; `docs/clients/desktop-component-policy.md` *(new)* | Add DD8 as a standing rule for implementers and reviewers: the sourcing order, the options to weigh when it falls short, the recorded component evaluation, where new components live, and the web view rule with its isolation rules. Add review checklist items that reject a web view, a weak widget or a new component without an evaluation, and a new component that sits in the app's source tree. |
| `docs/clients/native-app-state.md` | Replace the no-cache and no-queue rule with DD4. Add context and window fencing, role-change behaviour, setup handoff, receipted sends and pending edits. Add the dedicated terminal and talk connections, and the rule that web components hold no credentials. Preserve the legacy no-replay rule, approvals handling and Quit guarantees. |
| `docs/protocols/gateway-v4-client-contract.md` | Add the new methods, the `channels.status.changed` event, the cache-policy field, the effective-grant semantics under role ceilings, and profile schema v2. Add the DD9 additions: terminal `base64` encoding and detach, talk audio descriptors, `worktrees.status` and `worktrees.diff`, `memory.list` and `memory.put`, and `canvas.deleted`. |
| `docs/daemon-service.md`, `docs/platforms/windows.md`, `docs/gateway/multiple-gateways.md`, `docs/gateway/remote.md`, `docs/security/pre-identity-onboarding.md` | Document the actual service, trust, handoff and isolation boundaries: the Windows user task, `wss` profiles, the desktop setup handoff, and the one-managed-instance rule. |

### Non-goals for this plan

- A web view as the shell, or as a substitute for any native page (DD8).
- Loading plugin code into the app process.
- A web view terminal on Windows.
- `talk.client.*` direct WebRTC voice, and managed-room voice.
- Git write actions from the review pane: commit, merge, push, revert, checkout.
- Implementing the richer memory model as rows of this plan. W10.1 produces its plan and its epic.
- Linking several devices to one user profile.
- Daemon-side per-user isolation of sessions, secrets and memory.
- Queued external DMs.
- Plan DAG editing.
- Unattended setup.
- Updating remote daemons from the GUI.
- Mobile apps.
- A Flatpak build (Dec-D5).

Each is a candidate follow-up, not part of any gate here.

## 4. File-by-file impact

Paths are repository-relative. New files are marked.

| Files | Change and dependency |
|---|---|
| `docs/plans/metiq-desktop-app-2026-12-24.md`, `docs/plans/metiq-parity-native-2026-12-17.md` | This plan; and the amendments listed above. |
| `docs/clients/native-app-state.md`, `docs/protocols/gateway-v4-client-contract.md` | Replace the no-cache and no-queue rule with DD4; add context and window fencing, role-change behaviour, setup handoff and receipted sends. Preserve the legacy no-replay rule, approvals and Quit guarantees. |
| `docs/protocols/schema/gateway-v4/{gateway.schema.json, native-profile.schema.json}`, `desktop-features.json` *(new)*, `traces/`, `vectors/` | Extend curated definitions and profile versions; add the feature manifest and additive fixtures. `internal/gateway/protocol/contract/` and `scripts/client-conformance.sh` validate and generate tables and run all four clients (Go, C, Swift, C#). |
| `internal/gateway/methods/schema_methods.go`, `method_registry.go`, and the WS descriptor registration used by `internal/gateway/ws/runtime.go` | Add and advertise each new method with explicit role, scope and startup policy. Keep desktop-only surfaces out of legacy transports. Test registration and negative admission atomically with the handlers. |
| `internal/gateway/methods/config_schema.go`, `schema_config.go`; `cmd/metiqd/control_rpc_config.go`; `internal/config/redact.go` | Add the descriptor registry, strict desktop DTOs and handlers. Implement the dedicated safe projection with regression tests against nested credential leakage. Reuse the commit and managed-setting logic. |
| `internal/gateway/methods/schema_sessions.go`; `cmd/metiqd/control_rpc_chat_submit.go` *(new)*; `internal/gateway/chatsubmit/store.go` *(new)*; `cmd/metiqd/control_rpc_chat_history.go`; the `agent` admission owner in `cmd/metiqd/control_rpc_agents.go` | Add canonical DTOs, durable claims, run correlation and the cache-policy projection. Extract only the reusable admission entry point. Leave legacy send and abort dispatch in `control_rpc_sessions.go` unchanged. |
| `internal/gateway/methods/schema_tasks.go`; `cmd/metiqd/control_rpc_tasks.go`; `internal/store/state/models_tasks.go`; `internal/tasks/update.go` *(new)* | Validate and edit task specs and revisions through the existing service and store; add the plan detail projection and invalidations. Reuse `models_plans.go`; no plan persistence format change. Audit existing task writers before enabling concurrent edits. |
| `cmd/metiqd/control_rpc_users.go`; `internal/store/state/models_config.go`; `internal/gateway/userprofiles/role_policy.go` *(new)*; `internal/gateway/ws/{runtime.go, event_bus.go}` | Add the opt-in ceiling projection, suppress stale grants, and add channel and task invalidation handling. Wire producers at committed task transitions and the actual channel manager lifecycle. |
| `cmd/metiqd/{first_run_onboarding.go, onboarding.go, main.go}`; `cmd/metiqd/control_rpc_doctor.go` *(new)*; `internal/diagnostics/doctor.go` *(new)*; `cmd/metiq/doctor_cmd.go` | Add the private handoff, prepared-revision liveness and the safe doctor surface. Retain standalone CLI doctor behaviour. Pass explicit instance paths and context from startup. |
| `internal/daemonservice/{service.go, launchd.go, systemd.go, scm_windows.go}`; `internal/daemonservice/task_windows.go` *(new)*; `cmd/metiq/daemon_service_cmd.go` | Retain the Unix and SCM backends and the existing `Backend` interface. Add explicit Windows user-task backend selection and structured results. Touch existing backends only for shared status and ownership tests or required handoff fixes; this is not a supervisor rewrite. |
| `apps/linux/src/app/{main.c, controller.c, controller.h, trust.c, trust.h}`; in the same directory *(new)*: `workspace.c`, `desktop-store.c`, `desktop-outbox.c`, `service-controller.c`, `onboarding.c`, `os-integration.c` | Move windows and contexts apart; keep the controller test seam; wire native routes, the background database, durable sends, the lifecycle wizard and OS adapters. `surfaces/{chat, tasks, routines, library, capabilities, connections, settings, diagnostics}.c` *(new)* hold the feature projections and actions. `main.c` owns activation, overview and composition. `apps/linux/data/window.ui` supplies the adaptive shell. `apps/linux/{meson.build, src/app/meson.build}` add the modules and the pinned nostrc and SQLite dependencies. |
| `apps/linux/src/client/{client.c, profile-store.c, codec.c, metiq-client.h}`; `apps/linux/tests/` | Extend profile storage, qualified dial routing and the new desktop validators additively. Preserve the installed ABI and legacy callers. Tests add deterministic controller, store, wizard and route cases. |
| `apps/macos/Sources/MetiqApp/{AppStore.swift, DaemonProfiles.swift, MetiqApp.swift, Views.swift}`; in the same directory *(new)*: `DaemonContext.swift`, `WorkspaceState.swift`, `DesktopStore.swift`, `DesktopOutbox.swift`, `ServiceController.swift`, `OnboardingStore.swift`, `OSIntegration.swift` | Split app, context and window state; keep the injected `OperatorConnection`. Extract feature views into `Surfaces/{Chat, Tasks, Routines, Library, Capabilities, Connections, Settings, Diagnostics}.swift` *(new)*. Route and OS registration live in `MetiqApp.swift`. Add GRDB and tests in `Package.swift`; extend `Tests/MetiqAppTests` and `Tests/MetiqKitTests`. |
| `apps/macos/Sources/MetiqKit/{NativeProfile.swift, GatewayConnection.swift, DeviceVault.swift, WebSocket.swift, ReadModels.swift}` | Add profile v2 and dial qualification, update the request and receipt validators (`DesktopRequests`), and provide an independent protected cache-key slot. Keep gateway keys, tokens and signer bindings separate, and keep existing public calls compatible. |
| `apps/windows/` *(new)*: `Metiq.sln`, `Metiq.App/Metiq.App.csproj`, `Metiq.App/Package.appxmanifest`, `Metiq.Conformance`, `Metiq.Tests` | `Gateway/{GatewayConnection, DeviceVault, NativeProfileStore}.cs`: transport, credentials and profiles. `State/{AppStore, DaemonContext, WorkspaceState, DesktopStore, DesktopOutbox}.cs`: owner and storage boundaries. `Platform/{ServiceController, OnboardingController, OSIntegration}.cs`: native adapters. `Shell/MainWindow.xaml` and the section pages implement DD6. Keep the conformance executable independent of UI launch. |
| `.github/workflows/{ci.yml, release.yml, client-conformance.yml, linux-native.yml}`; `scripts/release/`; `apps/macos/build-app.sh` and bundle metadata; the Windows package manifest | Add the native runner matrix, including a Windows lane, and release gates. Extend the existing release producer work for MSIX, the Sparkle appcast, Linux packages and helper verification. |
| `docs/{daemon-service.md, platforms/windows.md, gateway/multiple-gateways.md, gateway/remote.md, security/pre-identity-onboarding.md}` | Document the actual service, trust, handoff and isolation boundaries. |
| `AGENTS.md`; `docs/clients/desktop-component-policy.md` *(new)* | The DD8 sourcing order, evaluation record, component destinations and web view rules, as standing guidance (W1.4). |
| nostrc (`nostr-gtk`, `nostr-gobject`); `apps/linux/subprojects/` *(new)*; `apps/macos/Packages/` *(new)*; `apps/windows/Packages/` *(new)* | Destinations for components that are extracted, reimplemented or newly written (DD8). Changes to nostrc land in that repository and reach metiq through the pinned commit. |
| `apps/windows/Metiq.App/Nostr/` *(new)*; `apps/windows/Metiq.Tests/` | The W5.9 signer settings and experimental relay-chat adapter on the library W5.7 chose. |
| `docs/plans/metiq-memory-graph-2026-12-24.md`; `internal/memory/` | W10.1: the memory relation model, planned and tracked as its own daemon epic. This plan changes no memory storage beyond `memory.list` and `memory.put`. |
| `docs/investigations/native-nostr-library-qualification.md` *(new)*; `apps/macos/Package.swift`; `apps/macos/Sources/MetiqIdentity/`; `apps/macos/Sources/MetiqKit/RelayChat/` | The W5.7 decision record, and the W5.8 move of macOS NIP-46, NIP-44, NIP-59 and NIP-17 code onto the qualified library. Keychain custody is untouched. |
| `internal/gateway/terminal/manager.go`; `internal/gateway/methods/schema_terminal.go`; `cmd/metiqd/control_rpc_workspace_surface.go`; `cmd/metiqd/control_rpc_terminal_attach.go` | Optional `base64` encoding with byte offsets, and detach on disconnect. The string stream and its UTF-16 `seq` stay the default for the Web UI. |
| `cmd/metiqd/control_rpc_talk.go`; `internal/gateway/talk/{session.go, catalog.go}`; `internal/gateway/methods/schema_talk.go`; `cmd/metiqd/realtime_provider_wiring.go`; `internal/realtimevoice/`; `internal/realtimestt/` | Catalog wired to the provider registries; audio format descriptors on session create; relay `endTurn` commits provider input. |
| `internal/gateway/worktrees/service.go`; `internal/gateway/methods/schema_worktrees.go`; `cmd/metiqd/control_rpc_workspace_surface.go`; `internal/agent/toolbuiltin/system_git.go` | `worktrees.status` and `worktrees.diff`, sharing Git plumbing with the agent tools without changing the tools' behaviour. |
| `cmd/metiqd/control_rpc_memory_provider.go`; `cmd/metiqd/control_rpc_ops.go`; `internal/gateway/methods/schema_common.go`; `internal/memory/record.go`; `cmd/metiqd/control_rpc_nodes.go`; `internal/gateway/ws/event_bus.go` | `memory.list` and `memory.put` on the atomic update path that MG1.3 of the memory graph plan delivers; the `canvas.deleted` event. W9.5 itself changes no memory storage format. |
| `apps/linux/src/app/` *(new)*: `webview-host.c`, `audio.c`, `surfaces/{workspace, voice, canvas, memory}.c`; `apps/linux/{meson.build, meson_options.txt}` | The web component host, the audio pipeline and the phase 9 surfaces. Optional Meson features for `vte-2.91-gtk4`, `webkitgtk-6.0`, `gtksourceview-5` and GStreamer, each resolved by its row's evaluation. |
| `apps/macos/Sources/MetiqApp/` *(new)*: `WebComponentHost.swift`, `AudioEngine.swift`, `Surfaces/{Workspace, Voice, Canvas, Memory}.swift`; `apps/macos/Package.swift`; bundle `Info.plist` and entitlements | The same, on `WKWebView` and `AVAudioEngine`. Adds the microphone usage string and the packages the evaluations select. |
| `apps/windows/Metiq.App/Platform/` *(new)*: `WebComponentHost.cs`, `AudioEngine.cs`; `apps/windows/Metiq.App/Shell/`; `Package.appxmanifest` | The same, on WebView2 and the Windows audio stack. Adds the microphone capability and WebView2 runtime detection. |

The Web UI and the legacy CLI are compatibility consumers, not targets of a desktop rewrite. Regression tests verify their unchanged wire calls, including the `internal/webui/src/js/views.js` config editor and session history behaviour.

## 5. Risks and migration

- **Old apps and daemons.** The v4 additions are additive. Older daemons get the legacy online composer, existing settings capabilities where they are safe, and no durable outbox. Rolling the app back does not read the new SQLite store or the `wss` profile directory. Leave v1 metadata and existing vault slots intact. Warn before a downgrade if unresolved sends or pending edits exist; do not offer to import them as legacy sends.
- **Durable state rollback.** Disable new submit admission and drain before a daemon downgrade. Keep receipt state and profile bindings across a binary rollback; never reconstruct receipts from client text. Preserve task revisions on forward upgrades. If rolling back to a writer that does not preserve revisions, keep desktop task edits disabled until re-upgrade and an authoritative reload. Role enforcement is not rollback-safe to an unaware binary: block a managed downgrade while it is enabled, unless the operator first restores a safe equivalent access policy.
- **Caching sensitive content.** The cache is scoped and is not an authorization source. On eviction, sign-out or key removal, purge local rows, the WAL and staging files; do not promise physical erasure on SSDs. If the vault key is lost, explain that the local cache and outbox cannot be recovered, and require explicit consent before a reset. The daemon remains authoritative.
- **Service takeover and release trust.** Never adopt an unowned registration or stop an external daemon. Keep release promotion blocked until signing authority, per-OS package verification and prior-generation rollback have been exercised. A passing test fixture is not release or transport qualification.
- **Restart during a drain.** A deferred restart is requested only after the outbox pauses, but a legacy writer, the Web UI or the CLI can still schedule one. Sends interrupted that way become `ambiguous` and are reconciled by `chat.submitStatus`; they are never replayed.
- **Three codebases.** Parity depends on the feature manifest and conformance gates holding. A feature that passes on two platforms does not ship; the manifest's platform exception field is the only sanctioned way to record a deliberate gap.
- **Windows is a from-scratch client.** It has no existing conformance runner, vault or profile store. W5.3 is the largest single item and sits on the critical path for every later gate.
- **External dependencies.** FIPS transport (`swarmstr-j62i.38`, `.35`) gates only the `fips` option. Release identity and signing (`swarmstr-j62i.49`, `.50`, `.51`) gate G8. Neither blocks phases 1–7.
- **Web components widen the attack surface.** A web view runs agent-written and plugin-written HTML next to an app that holds gateway credentials. The DD8 isolation rules and their four tests are the control, and each rule is tested on each engine. A web component that cannot meet a rule on a platform does not ship there.
- **The terminal is an unconfined admin shell on the daemon host.** On a remote daemon it is remote command execution by design. The plan adds no new privilege: it uses the existing admin-gated methods, labels the context, confirms the first remote open, and keeps terminal content out of the cache and notifications. It does not add confinement; that is a daemon decision.
- **Voice quality depends on echo cancellation and device handling.** Both vary by hardware, most of all on Windows, and neither can be proved by unit tests. G9 carries manual checks per platform.
- **Third-party library risk.** The Nostr shortlist is one small single-maintainer project and two alpha bindings; the terminal, Markdown and source-view candidates on Windows are prerelease. Each adopted library is pinned, has a fork fallback, and sits behind an app-owned interface so it can be replaced. If W5.8 regresses a fixture, `MetiqIdentity` stays until the library is fixed.
- **Optional engines.** WebKitGTK 6.0, VTE for GTK4 and the WebView2 runtime are not present everywhere. Each is optional at build or run time, and its surfaces degrade to unavailable.
- **Phases 9 and 10 and the first release.** By decision, G8 does not wait for G9 or G10. Their features are capability-gated and ship in the first signed update after their own gate.
- **Components that go upstream.** A component destined for nostrc depends on that repository's review and on a pin bump here (Dec-D5), and a self-contained package costs more than code written in place: its own API, tests and documentation. Rows that build one are sized for that. A row is not blocked on upstream acceptance of a package; it is blocked on a nostrc change it consumes.
- **Memory work reaches into phase 9.** The memory graph plan is written and sizes the daemon work at 30 rows. W9.5 waits for the third of them (MG1.3, the atomic update), so W9.13 and G9 wait for it too. The rest of that epic stays behind phase 10, which is separate so that it cannot hold phase 9 any further.
- **Windows has no terminal until a native control qualifies.** That is a deliberate gap, recorded in the manifest. The extraction of the Windows Terminal control is the most likely way to close it, and its feasibility without a local pseudo-console is unproven.
- **Wake word is required everywhere.** Platform recognisers do not guarantee on-device detection for every locale, so at least Windows and Linux are expected to need a bundled keyword-spotting model, with its size, licence and accuracy to qualify.
- **Older daemons and phase 9.** Without the DD9 additions, the terminal is unavailable; worktrees list without status or diff; memory offers search without browse or edit; canvases refresh on entry. Talk is offered only where the session declares its audio format.

## 6. Phases, gates and verification

Contract changes land atomically with server registration, authorization and fixtures. UI work can proceed against fixtures, but a feature cannot be enabled before its daemon gate.

| Phase | Blockers | Gate |
|---|---|---|
| **1. Freeze contracts and baseline** | none | **G1.** Every consumed RPC is confirmed against its handler; profile, route and method matrices are frozen. Existing `bash scripts/client-conformance.sh go`, the Linux Meson tests and macOS `swift test` pass unchanged. `TestDesktopFeatureRegistryMatchesDescriptors` is added. Current-version and previous-version fixtures are captured separately. |
| **2. Daemon setup and lifecycle** | 1 | **G2.** `TestDesktopSetupHandoffResume`, `TestSetupLiveProviderBindsPreparedRevision`, `TestActivationResponsePrecedesHandoff`, `TestDoctorSanitizesOutput`, `TestUserTaskRefusesForeignRegistration`. Exercise fake runners and real Unix user supervisors and Windows Task Scheduler. Manually interrupt each wizard phase; test an existing-user install, a service conflict, non-elevated Windows, and a configured gateway port held by an unmanaged daemon. |
| **3. Daemon safe settings, roles and live management** | 1 | **G3.** `TestDesktopConfigPatchPreservesSecrets`, `TestDesktopConfigConflict`, `TestDesktopPatchDeferRestart`, `TestRoleCeilingRevokesLiveAdmission`, `TestTaskUpdateRevisionAndCycle`, `TestChannelHealthInvalidatesAfterTransition`. Test two users and two daemons for cross-context denial. Exercise a failed durable commit and unchanged secret values. |
| **4. Receipted turns and offline eligibility** | 1 | **G4.** `TestChatSubmitConcurrentDuplicate`, `TestChatSubmitPayloadConflict`, `TestChatSubmitCrashAfterClaim`, `TestChatSubmitReceiptOwner`, `TestHistoryCachePolicyIncognito`. Fault-inject before claim, after claim, after launch, and before the RPC reply. Prove no second launch and no automatic replay across app and daemon restarts. |
| **5. Native shells, trust and transport parity** | 1 | **G5.** Windows C# vectors, trace runner and live v4 gate. `ProfileWSSRequiresValidTLS`, `RemoteNeverReadsLocalBootstrap`, `MultiDaemonLateReplyFence`, `WindowCloseKeepsSubscriptions`, `QuitDrainsContexts`, `ReconnectResumesAfterNetworkEvent` on all three platforms. Verify split and list focus with GTK keyboard and screen reader, VoiceOver, Narrator, high contrast and narrow windows. Qualify FIPS routing independently per platform; a failed qualification disables only FIPS. The Nostr library qualification record (W5.7) exists; the macOS signer and relay-chat fixtures pass on the migrated stack (W5.8); and the Windows signer and relay-chat adapter passes the same fixtures (W5.9). |
| **6. Encrypted stores and native chat** | 4, 5 | **G6.** `OutboxCommitBeforeSend`, `OutboxAmbiguousNeverReplays`, `OutboxProfileSwitchDoesNotRetarget`, `HistoryOlderPagePreservesCheckpoint`, `CacheLockedAndDiskFullPreserveDraft`, `CacheRejectsIncognitoAndOtherPrincipal`, `PendingEditMergesPerTarget`, `PendingEditIndeterminateReconcilesByValue`. Inspect the database and WAL with synthetic canaries; use explicit socket and database barriers. Manually exercise long sessions, active steering races, download cancellation and reconnect during a stream. |
| **7. Native management and planning** | 3, 5 | **G7.** Shared feature-matrix tests for a missing method, a missing scope and a server denial. `ConfigEventDuringEdit`, `DeferredRestartPausesOutbox`, `PendingEditNeverAutoApplies`, `TaskReorderDoesNotDispatch`, `ApprovalNotificationCannotDecide`, `AgentSwitchDoesNotRetargetDraft`. Live-smoke each page against real configured providers and channels, or clearly labelled fixture adapters. Test OAuth cancellation and stale approvals. |
| **8. Graphical onboarding, OS integrations and signed release** | 2, 5, 6, 7 | **G8.** Test fresh, existing, interrupted and rollback installs on all target architectures. Confirm that app Quit leaves the daemon running, autostart is opt-in, hotkey collisions degrade gracefully, stale deep links are inert, and the Windows tray restores after an Explorer restart. Verify release signatures, notarization, signed MSIX App Installer upgrades, Linux package dependency pairing, and rollback against retained user data. |
| **9. Voice, terminal, review, web content and memory** | 1 for the daemon rows; 5, 6, 7 for the client rows; W9.5 also waits for MG1.3 of the memory graph plan | **G9.** Daemon: `TestTerminalBase64PreservesSplitUTF8`, `TestTerminalDetachedSessionReattaches`, `TestTalkCatalogListsRegisteredProviders`, `TestTalkSessionDeclaresAudioFormat`, `TestWorktreeDiffBoundedAndPathConfined`, `TestMemoryPutSupersedes`, `TestMemoryListHonoursPrivateScope`, `TestCanvasDeleteEmitsEvent`. Clients, on all three platforms: the four DD8 web component tests, `McpAppReadOnlyViewCannotCallTool`, `BoardFrameBridgeRejectsForeignFrame`, `TerminalFloodDoesNotDropChat`, `TerminalReplayGapIsMarked`, `TalkBargeInFlushesPlayback`, `TalkAudioNeverPersisted`, `WakeWordAudioStaysOnDevice`, `WakeWordStopsWhenLocked`, `ReviewPaneHasNoWriteAction`, `MemoryForgetRequiresConfirmation`. Every row's component evaluation is recorded, and every new component sits in nostrc or a package. Manual, per platform: echo cancellation on speakers, a device change mid-session and a denied microphone; wide characters, resize and a full-screen program in the terminal; a missing WebView2 runtime and a build without WebKitGTK; wake-word false accepts and misses in a quiet and a noisy room; keyboard and screen-reader passes through the terminal and each web component. The terminal items apply to Windows only if a native control has qualified; otherwise the manifest records the exception. |
| **10. Memory graph** | 9 (W9.13), and the contract gate of the memory epic that W10.1 creates | **G10.** The memory epic's contract gate has passed. On all three platforms: `MemoryGraphHidesEdgeToInvisibleRecord`, `MemoryGraphPagesLargeNeighbourhood`, `MemoryLinkRequiresAdmin`, `MemoryLinkEditSupersedesNotRewrites`, `MemoryRecentViewRefreshesOnChange`, `MemoryPinTogglesInPlace`, `MemoryPairingShowsCodeBeforeTransfer`, `MemoryPairingAbortsOnMismatch`. The graph component's evaluation is recorded and any new component sits in nostrc or a package. Manual: a graph of several thousand records stays responsive; keyboard and screen-reader access to nodes, edges and filters; two devices are connected to one signer, a memory written on one appears on the other, and a device whose session is revoked in the signer stops receiving; a key copy between two devices completes with matching codes. |

**Commands.**
- Go: `go test -race ./cmd/metiqd ./internal/gateway/... ./internal/tasks/... ./internal/daemonservice/... ./internal/memory/... ./internal/canvas/...` on the applicable native runners, plus the repository's pre-push set (`go vet`, `go build`, `go test`).
- Linux: `meson test -C <linux-build> --print-errorlogs`.
- macOS: `swift test --package-path apps/macos`.
- Windows: `dotnet test apps/windows/Metiq.sln`.
- Conformance: `bash scripts/client-conformance.sh <client>` for each of the four clients. Run the live-daemon matrix separately from the unit and trace suites.

**Test discipline.** Relay qualification uses scoped subscriptions, explicit EVENT, EOSE, OK, CLOSED and AUTH handling, event-ID dedupe and subscription cleanup. All suites use deterministic event, process and commit barriers rather than sleeps. A deadline fails an operation; it never proves completion.

## 7. Execution index

One Beads issue per row. Sizes: S (under a day), M (1–3 days), L (about a week), XL (more than a week). "Three platforms" means the row is done only when Linux, macOS and Windows all pass.

### Phase 1 — Freeze contracts and baseline (G1)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W1.1 | Trace and freeze every RPC the desktop will consume. | The §2.9 boundaries are traced; request and consumed-response fields for every DD6 method are captured as fixtures from real handlers; current- and previous-version fixtures exist separately; the existing Go conformance run, the Linux Meson tests and macOS `swift test` pass unchanged. | `docs/protocols/schema/gateway-v4/traces/`, `internal/gateway/protocol/contract/`, `cmd/metiqd/control_rpc_*.go` | none | L |
| W1.2 | Create the desktop feature manifest and its generators. | `desktop-features.json` lists every feature with methods, events, grant predicate, offline mode and minimum daemon build; generators emit identifier, validation and availability tables for C, Swift and C#; `TestDesktopFeatureRegistryMatchesDescriptors` passes in CI. | `docs/protocols/schema/gateway-v4/desktop-features.json`, `internal/gateway/protocol/contract/`, `scripts/client-conformance.sh` | W1.1 | M |
| W1.3 | Define native profile schema v2 for `wss`. | `native-profile.schema.json` validates v1 unchanged and v2 `wss`; shared vectors cover accepted and rejected endpoints, the sibling-directory rule and duplicate-ID rejection. | `docs/protocols/schema/gateway-v4/native-profile.schema.json`, `vectors/` | none | S |
| W1.4 | Amend the earlier contracts and plans, and publish the component policy. | The amendments table in §3 is applied; `native-app-state.md` and the client contract describe DD1, DD2 and DD4; the December plan marks Dec-D7 superseded and Dec-D3, D8, D9, D10 amended; `AGENTS.md` and the new policy document carry the DD8 sourcing order, the evaluation record and the web view rules, with a review checklist item. | `docs/clients/native-app-state.md`, `docs/protocols/gateway-v4-client-contract.md`, `docs/plans/metiq-parity-native-2026-12-17.md`, `AGENTS.md`, `docs/clients/desktop-component-policy.md` | W1.1 | S |
| W1.G | Close gate G1. | Every test and check in the G1 row of §6 is recorded as passed in the issue. | §6 | W1.1–W1.4 | S |

### Phase 2 — Daemon setup and lifecycle (G2)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W2.1 | Private desktop setup handoff. | A parent process receives the setup endpoint and token in frame 1, and the normal gateway endpoint or a startup failure in frame 2; closing the pipe stops the daemon gracefully; nothing appears in argv, environment, stdout or logs; crash resume rotates only an unsealed verifier; CLI output is unchanged; `TestDesktopSetupHandoffResume` and `TestActivationResponsePrecedesHandoff` pass on Unix and Windows. | `cmd/metiqd/first_run_onboarding.go`, `cmd/metiqd/onboarding.go`, `cmd/metiqd/main.go` | W1.1 | M |
| W2.2 | Live provider verification in `setup.verify`. | `providerCheck: "live"` returns `passed \| failed \| unsupported` bound to the prepared revision; changed inputs invalidate it; presence-only adapters report `unsupported`; errors are sanitized; a cancelled check is `failed: cancelled` and never recorded as passed; `TestSetupLiveProviderBindsPreparedRevision` passes. | `cmd/metiqd/onboarding.go`, provider adapters under `internal/agent` | W1.1 | M |
| W2.3 | Gateway-exposed doctor. | `diagnostics.doctor` returns sanitized checks for an admin; the CLI doctor uses the same package and behaves as before; the bootstrap path discrepancy is resolved; `TestDoctorSanitizesOutput` passes. | `internal/diagnostics/doctor.go`, `cmd/metiqd/control_rpc_doctor.go`, `cmd/metiq/doctor_cmd.go`, `internal/gateway/methods/schema_methods.go` | W1.1 | M |
| W2.4 | Windows per-user task backend. | `metiq daemon … --user-task --json` installs, starts, stops, reports and uninstalls a fixed-name task for the current interactive user without elevation; foreign registrations are refused; stop is confirmed by process exit; SCM behaviour is unchanged; `TestUserTaskRefusesForeignRegistration` passes on a native Windows runner. | `internal/daemonservice/task_windows.go`, `internal/daemonservice/service.go`, `cmd/metiq/daemon_service_cmd.go`, `.github/workflows/ci.yml` | W1.1 | L |
| W2.G | Close gate G2. | Every test and manual check in the G2 row of §6 is recorded as passed, including runs against real launchd and systemd user supervisors, each interrupted wizard phase, and the service-conflict and port-conflict cases. | §6 | W2.1–W2.4 | M |

### Phase 3 — Daemon safe settings, roles and live management (G3)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W3.1 | Typed, secret-safe config read. | `config.desktopSchema` and `config.desktopGet` are registered and advertised; only verified fields are published; sensitive fields are presence-only; regression tests prove no nested credential leaks. | `internal/gateway/methods/config_schema.go`, `schema_config.go`, `method_registry.go`, `cmd/metiqd/control_rpc_config.go`, `internal/config/redact.go` | W1.1 | L |
| W3.2 | Safe config field write. | `config.desktopPatch` requires `baseHash`, rejects sensitive, unknown and managed paths and redaction markers, commits through `commitRuntimeConfigMutation`, and emits one value-free `config.updated`; `restart: "defer"` persists without queuing a restart; a failed durable commit leaves config and secrets unchanged; `TestDesktopConfigPatchPreservesSecrets`, `TestDesktopConfigConflict` and `TestDesktopPatchDeferRestart` pass. | `cmd/metiqd/control_rpc_config.go`, `internal/gateway/methods/config_mutation.go`, `cmd/metiqd/main.go` | W3.1 | M |
| W3.3 | Credential entry without round-tripping secrets. | Provider, channel and MCP writers are audited for secret-reference support; missing cases gain a narrow setter or reference integration; a failed config step after a successful secret write is observable and cleanable. | `cmd/metiqd/control_rpc_ops.go`, `internal/secrets/`, `internal/gateway/methods/config_mcp.go` | W3.1 | M |
| W3.4 | Task editing and plan reads. | `tasks.update` enforces `expected_revision`, editable state, dependency existence, known agent and acyclicity; `TaskSpec.revision` advances on every writer; `plans.get` returns the plan and approval projection; every durable task commit emits a `task` invalidation; `TestTaskUpdateRevisionAndCycle` passes. | `internal/tasks/update.go`, `internal/gateway/methods/schema_tasks.go`, `cmd/metiqd/control_rpc_tasks.go`, `internal/store/state/models_tasks.go` | W1.1 | L |
| W3.5 | Channel health invalidation event. | `channels.status.changed` is emitted after real lifecycle and health transitions, carries no secrets or health text, and is delivered only to callers allowed `channels.status`; `TestChannelHealthInvalidatesAfterTransition` passes. | `internal/gateway/ws/event_bus.go`, the channel manager under `internal/gateway/channels/` | W1.1 | S |
| W3.6 | Opt-in role ceilings. | With `control.enforce_user_roles` on, the effective grant in `hello-ok` is the intersection of credential grant and role ceiling; a missing or malformed role denies; a role or config change closes affected sockets and is rechecked at request and private-event admission; enabling requires a verified owner recovery route; a daemon-side test with two users on two daemons proves cross-context denial; `TestRoleCeilingRevokesLiveAdmission` passes. | `internal/gateway/userprofiles/role_policy.go`, `internal/gateway/ws/runtime.go`, `cmd/metiqd/control_rpc_users.go`, `internal/store/state/models_config.go` | W1.1 | L |
| W3.G | Close gate G3. | Every test and check in the G3 row of §6 is recorded as passed. | §6 | W3.1–W3.6 | S |

### Phase 4 — Receipted turns and offline eligibility (G4)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W4.1 | Durable receipt store. | Claims are unique per `(subject, message_id)`, assign the run ID, survive restart, never expire into re-admission, shrink to tombstones once settled, enforce a per-principal quota on unresolved claims, and fail closed on commit failure. | `internal/gateway/chatsubmit/store.go` | W1.1 | M |
| W4.2 | `chat.submit` and `chat.submitStatus`. | Submit claims before launch and passes the claimed run ID into `launchManagedRun`; it routes through the extracted `agent` admission entry point and returns `accepted \| rejected \| unknown`; an unknown session and a mismatched `agentId` are rejected; the durable user transcript entry carries the client message ID; duplicates return the existing receipt; digest mismatch conflicts; status is owner-bound; `TestChatSubmitConcurrentDuplicate`, `…PayloadConflict`, `…CrashAfterClaim`, `…ReceiptOwner` pass with fault injection at all four points. | `cmd/metiqd/control_rpc_chat_submit.go`, `cmd/metiqd/control_rpc_agents.go`, `internal/gateway/methods/schema_sessions.go`, `method_registry.go` | W4.1 | L |
| W4.3 | Cache policy in history and session lists. | Session rows and `chat.history` carry a cache-policy decision; incognito sessions are never cacheable; `chat.history` exposes the client message ID recorded by W4.2; `TestHistoryCachePolicyIncognito` passes. | `cmd/metiqd/control_rpc_chat_history.go`, `internal/gateway/methods/schema_sessions.go` | W4.2 | M |
| W4.G | Close gate G4. | Every test in the G4 row of §6 is recorded as passed, with fault injection at all four points and restarts of both app and daemon. | §6 | W4.1–W4.3 | S |

### Phase 5 — Native shells, trust and transport parity (G5)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W5.1 | Linux workspace shell. | `Desktop`, `DaemonContext` and `WorkspaceWindow` are separate owners; the nine sections route through one adaptive shell; two daemons stay connected at once; `MultiDaemonLateReplyFence`, `WindowCloseKeepsSubscriptions`, `QuitDrainsContexts` and `ReconnectResumesAfterNetworkEvent` pass; existing controller tests pass unchanged; keyboard, screen-reader and narrow-window checks and the HIG review are recorded under `swarmstr-guvx`. | `apps/linux/src/app/{main.c, controller.c, workspace.c}`, `apps/linux/data/window.ui`, `apps/linux/tests/controller.c` | W1.2 | L |
| W5.2 | macOS workspace shell. | `DaemonContext` and `WorkspaceState` are extracted; typed destinations cover the nine sections; several windows share contexts; reconnect no longer stops after six attempts; the same four fence, lifecycle and reconnect tests pass; VoiceOver pass recorded under `swarmstr-4b9z`. | `apps/macos/Sources/MetiqApp/{AppStore.swift, DaemonContext.swift, WorkspaceState.swift, Views.swift, MetiqApp.swift}` | W1.2 | L |
| W5.3 | Windows client foundation. | `apps/windows` builds a packaged WinUI 3 app with gateway connection, device vault, profile store, workspace shell and a standalone conformance runner; C# passes the shared signing vectors, trace suite and live v4 gate; v2 `wss` profiles and the token-before-profile pairing order are implemented from the start; the four fence, lifecycle and reconnect tests pass; a native Windows CI lane runs `dotnet test`; Narrator and high-contrast pass recorded. | `apps/windows/**`, `.github/workflows/{ci.yml, client-conformance.yml}`, `scripts/client-conformance.sh` | W1.2, W1.3 | XL |
| W5.4 | `wss` profiles and corrected pairing order on Linux and macOS. | Both clients admit v2 `wss` profiles under system PKI, refuse redirects and plaintext fallback, never offer local trust options to a remote profile, and persist a profile only after the device token is stored; `ProfileWSSRequiresValidTLS` and `RemoteNeverReadsLocalBootstrap` pass. Windows meets the same tests inside W5.3. | `apps/linux/src/app/{trust.c, controller.c, main.c}`, `apps/linux/src/client/{profile-store.c, client.c}`, `apps/macos/Sources/MetiqKit/{NativeProfile.swift, WebSocket.swift}`, `apps/macos/Sources/MetiqApp/DaemonProfiles.swift` | W1.3, W5.1, W5.2 | M |
| W5.5 | FIPS dial qualification per platform. | Each platform either passes live interface and peer verification for `fips` profiles or shows the option as unavailable; no fallback to ordinary IPv6. | `apps/linux/src/client/{client.c, identity.c}`, `apps/macos/Sources/MetiqKit/FIPSPeerAddress.swift`, `apps/windows/Metiq.App/Gateway/` | W5.3, W5.4, `swarmstr-j62i.38` | M |
| W5.6 | nostrc signer integration in the Linux build. | `metiq-desktop` links the pinned `nostr`, `nip46` and `grotto-panels-0` statically per Dec-D5, and the signer panel uses the Grotto panels; a smoke test qualifies static linking of their GType and GResource registration; license attribution ships in the package. Other nostrc modules are linked by the rows that consume them. | `apps/linux/meson.build`, `apps/linux/src/app/meson.build`, `apps/linux/src/app/signer-panel.c` | W5.1 | M |
| W5.7 | Qualify a platform-native Nostr library for macOS and for Windows. | A decision record applies every DD1 criterion to each shortlisted candidate, on a build in the shipping configuration. The specification's NIP-44 v2 vectors and the shared repository vectors pass. Both NIP-46 flows, and recovery of a publish and a subscription on an AUTH-required relay, run against a real relay with explicit EVENT, EOSE, OK, CLOSED and AUTH handling and no sleeps. Shipped size per architecture, licence, maintenance and signing are recorded. One library is chosen per platform, or the nostrc binding fallback is chosen with its ABI requirements listed. | `docs/investigations/native-nostr-library-qualification.md`, `apps/macos/Package.swift`, `docs/protocols/schema/gateway-v4/vectors/` | W1.1 | M |
| W5.8 | Move the macOS Nostr code onto the qualified library. | The NIP-46 client in `MetiqIdentity` and the relay-chat NIP-44, NIP-59 and NIP-17 code call the chosen library, behind an app-owned interface; no hand-written protocol or cipher code remains beside it; keys stay in Keychain per Dec-D9; the signer settings and relay-chat fixtures pass unchanged. If W5.7 chose no library, this row records the gaps of `MetiqIdentity` against the criteria and closes without a migration. | `apps/macos/Sources/MetiqIdentity/`, `apps/macos/Sources/MetiqKit/RelayChat/`, `apps/macos/Package.swift` | W5.2, W5.7 | M |
| W5.9 | Windows NIP-46 signer and relay-chat adapter. | Signer settings pair through `bunker://` and `nostrconnect://` on the library W5.7 chose, or on the nostrc binding if W5.7 chose the fallback; signer secrets sit in OS-protected storage, separate from gateway credentials; the experimental relay-chat adapter passes the shared relay-chat fixtures with explicit EVENT, EOSE, OK, CLOSED and AUTH handling, event-ID dedupe, exponential backoff and subscription cleanup, and no sleeps; relay chat stays experimental under the same release gate as on Linux and macOS; no gateway RPC, bearer or outbox entry crosses it. | `apps/windows/Metiq.App/Nostr/`, `apps/windows/Metiq.Tests/`, `docs/protocols/schema/gateway-v4/vectors/` | W5.3, W5.7 | L |
| W5.G | Close gate G5. | Every test and check in the G5 row of §6 is recorded as passed on all three platforms, including the accessibility passes, the per-platform FIPS qualification result and the Nostr library qualification record. | §6 | W5.1–W5.9 | M |

### Phase 6 — Encrypted stores and native chat (G6)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W6.1 | Encrypted desktop store. Three platforms. | Per-namespace SQLCipher databases with vault-held raw keys, the four tables, the six snapshot kinds, retention and purge rules; the minimum SQLCipher release is pinned, and the store refuses to open on an older library or when the cipher is absent; the GRDB and `Microsoft.Data.Sqlite` packaging routes are settled and recorded; `CacheLockedAndDiskFullPreserveDraft` and `CacheRejectsIncognitoAndOtherPrincipal` pass; canary inspection finds no plaintext in the database or WAL. | `apps/linux/src/app/desktop-store.c`, `apps/macos/Sources/MetiqApp/DesktopStore.swift`, `apps/windows/Metiq.App/State/DesktopStore.cs`, `apps/macos/Package.swift` | W5.1, W5.2, W5.3 | L |
| W6.2 | Snapshot flow and history checkpoints. Three platforms. | Saved projections load first; subscribe precedes reads; one in-flight read and one dirty bit per query; history deltas append only with a matching checkpoint; `HistoryOlderPagePreservesCheckpoint` passes. | the store files above, `apps/*/…/DaemonContext.*` | W6.1, W4.3 | M |
| W6.3 | Durable outbox over `chat.submit`. Three platforms. | The DD4 transitions are implemented; `OutboxCommitBeforeSend`, `OutboxAmbiguousNeverReplays`, `OutboxProfileSwitchDoesNotRetarget` pass; older daemons fall back to the online composer. | `apps/linux/src/app/desktop-outbox.c`, `apps/macos/Sources/MetiqApp/DesktopOutbox.swift`, `apps/windows/Metiq.App/State/DesktopOutbox.cs` | W6.1, W4.2 | L |
| W6.4 | Pending-edit store and state machine. Three platforms. | The `pending_edit` table holds one row per target and merges later edits; submission batches config edits into one conditional patch; a moved base yields `conflict`, a changed schema yields `failed: schema_changed`, and an indeterminate submit reconciles by value; `PendingEditMergesPerTarget` and `PendingEditIndeterminateReconcilesByValue` pass against fixtures. The UI arrives in W7.7. | the store files of W6.1 | W6.1, W3.2, W3.4 | M |
| W6.5 | Native chat workspace. Three platforms. | Virtualized timeline, tool cards, gated reasoning, targeted steering, agent and model controls, online attachments, artifact downloads, and the approvals, plugin-approval, question and operator-input inbox behave as DD6 specifies; on Linux the timeline uses `nostr-gtk-1.0` rendering where it accepts daemon-owned content; manual checks for long sessions, steering races, download cancellation and reconnect mid-stream are recorded. | `apps/linux/src/app/surfaces/chat.c`, `apps/macos/Sources/MetiqApp/Surfaces/Chat.swift`, `apps/windows/Metiq.App/Shell/` | W6.2, W6.3 | XL |
| W6.G | Close gate G6. | Every test and manual check in the G6 row of §6 is recorded as passed on all three platforms, including the database and WAL canary inspection. | §6 | W6.1–W6.5 | M |

### Phase 7 — Native management and planning (G7)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W7.1 | Settings: providers, models, secrets, DM policy. Three platforms. | Schema-driven forms render from `config.desktopSchema`; credentials are write-only; the conflict flow works; `ConfigEventDuringEdit` passes; saves defer restarts, and **Restart Daemon** runs the preflight and pauses the outbox first (`DeferredRestartPausesOutbox`). | `surfaces/settings.*` on each platform | W3.2, W3.3, W5.1–W5.3 | L |
| W7.2 | Connections: channels, sender pairing, devices, nodes. Three platforms. | Channel status refreshes on `channels.status.changed`; WhatsApp QR and pairing-code flows work; device and node pairing, rename, remove and token controls work; destructive actions confirm. | `surfaces/connections.*` | W3.5, W5.1–W5.3 | L |
| W7.3 | Capabilities: plugins, skills, MCP. Three platforms. | Browse, install, update, enable and remove work; known `plugins.uiDescriptors` render natively; skill upload works; MCP OAuth opens only validated URLs and handles cancellation. | `surfaces/capabilities.*` | W5.1–W5.3 | L |
| W7.4 | Agents, environments and tenancy. Three platforms. | Daemon picker, user badge from `users.self`, admin user and role management, and an agent picker that supplies an explicit agent; `AgentSwitchDoesNotRetargetDraft` passes; two users on two daemons cannot cross contexts; no "switch user" control exists. | `surfaces/settings.*`, `DaemonContext.*`, `WorkspaceState.*` | W3.6, W5.1–W5.3 | L |
| W7.5 | Tasks, plans, subagents, boards, suggestions. Three platforms. | Task list, detail, create, edit, cancel and resume; plan view from `plans.get`; live subagents with steer and stop; local visual ordering; suggestions accept and dismiss; board `plugin` widgets render as native cards, and `html`, `mcp-app` and `canvas-doc` widgets show a placeholder until phase 9; `TaskReorderDoesNotDispatch` passes. | `surfaces/tasks.*` | W3.4, W6.5 | L |
| W7.6 | Routines, Library, Overview and Diagnostics. Three platforms. | Cron jobs with history and explicit manual run; artifact library; overview with health and usage; diagnostics page from `diagnostics.doctor`; the feature-matrix tests for missing method, missing scope and server denial pass on every page. | `surfaces/{routines, library, diagnostics}.*`, overview in the shell | W2.3, W5.1–W5.3 | L |
| W7.7 | Pending-edit UI and review prompt. Three platforms. | Offline settings and task forms render from the cached schema and agent snapshots; pending rows show beside their fields; reconnect shows a review prompt and applies nothing without a user action; conflicts enter the DD5 flow; editors are online-only when offline storage is off; `PendingEditNeverAutoApplies` passes. | `surfaces/{settings, tasks}.*` | W6.4, W7.1, W7.5 | M |
| W7.G | Close gate G7. | Every test and check in the G7 row of §6 is recorded as passed on all three platforms, including a live smoke of each page, OAuth cancellation and stale approvals. | §6 | W7.1–W7.7 | M |

### Phase 8 — Graphical onboarding, OS integrations and signed release (G8)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W8.1 | Service controller adapters. Three platforms. | Each app drives the verified CLI for `status`, `install`, `start`, `stop`, `restart`, `uninstall` on the one managed local instance; mutations are serialized; an unknown outcome triggers a status query; helper signature and ownership are verified before each call. | `apps/linux/src/app/service-controller.c`, `apps/macos/Sources/MetiqApp/ServiceController.swift`, `apps/windows/Metiq.App/Platform/ServiceController.cs` | W2.4, W5.1–W5.3 | M |
| W8.2 | Graphical onboarding wizard. Three platforms. | The DD3 state machine runs end to end over the setup handoff: identity, configuration, live provider check, activation, pairing, service; every phase is interruptible and resumable through `setup.detect`; an existing daemon is left untouched; a service failure leaves setup committed. | `apps/linux/src/app/onboarding.c`, `apps/macos/Sources/MetiqApp/OnboardingStore.swift`, `apps/windows/Metiq.App/Platform/OnboardingController.cs` | W2.1, W2.2, W5.4, W6.1, W8.1 | L |
| W8.3 | Status item, notifications and autostart. Three platforms. | The five icon states and the menu are implemented; notification actions carry only routes; `ApprovalNotificationCannotDecide` passes; app autostart is opt-in and separate from service autostart; a window restores when no tray exists; the Windows tray survives an Explorer restart. | `apps/linux/src/app/os-integration.c`, `apps/macos/Sources/MetiqApp/OSIntegration.swift`, `apps/windows/Metiq.App/Platform/OSIntegration.cs` | W6.5, W8.1 | L |
| W8.4 | Quick Entry, deep links and command palette. Three platforms. | The global shortcut is opt-in and degrades on conflict; `metiq://open` parses strictly and is inert for unknown or unauthorized routes; the palette navigates only. | the OS integration files above, `Info.plist`, `Package.appxmanifest`, `apps/linux/data/org.metiq.Desktop.desktop` | W8.3 | M |
| W8.5 | Packaging and updates. | Windows signed MSIX with helpers in a stable per-user location and App Installer updates; macOS signed, notarized bundle with nested helpers and Sparkle; Linux packages paired with `metiq`; staged generations with one retained previous pair. | `.github/workflows/release.yml`, `scripts/release/`, `apps/macos/build-app.sh`, `apps/windows/Metiq.App/Package.appxmanifest` | W8.2, `swarmstr-j62i.49`, `.50`, `.51` | L |
| W8.6 | Release qualification. | The G8 install matrix (fresh, existing, interrupted, rollback) passes on every target architecture; app Quit leaves the daemon running on every platform; accessibility passes are recorded per platform; the manual checklists in `docs/clients/` are extended and a Windows checklist is added. | `docs/clients/{linux, macos, windows}-app-manual-checklist.md` | W8.3, W8.4, W8.5 | M |
| W8.G | Close gate G8. | Every test and check in the G8 row of §6 is recorded as passed, and release promotion is unblocked. | §6 | W8.1–W8.6 | S |

### Phase 9 — Voice, terminal, review, web content and memory (G9)

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W9.1 | Trace and freeze the phase 9 surfaces. | Request and consumed-response fields for the `talk.*`, `terminal.*`, `worktrees.*`, `canvas.*`, `mcp.app.*`, `memory.*` and `sessions.files.*` calls the apps will use, and the board frame-bridge messages, are captured as fixtures from real handlers. The MCP Apps bridge messages are fixed against the specification and one real server. The manifest gains the phase 9 features and the `workspace` route. Four open facts are settled and recorded: the effective `terminal.upload` limit under the message cap, the scopes of `canvas.update` and `canvas.delete`, the ownership check behind `worktrees.list`, and that a second operator connection for one device is admitted. | `docs/protocols/schema/gateway-v4/traces/`, `docs/protocols/schema/gateway-v4/desktop-features.json`, `cmd/metiqd/control_rpc_talk.go`, `cmd/metiqd/control_rpc_workspace_surface.go`, `cmd/metiqd/control_rpc_mcp_app.go`, `cmd/metiqd/control_rpc_board.go` | W1.2 | M |
| W9.2 | Terminal stream for native emulators. | `encoding: "base64"` on open and attach yields `dataBase64` with byte offsets and a byte-exact replay buffer; the default string stream is unchanged; `detachOnDisconnect` keeps a session running and listed as detached until it is attached or closed, with no timer; `TestTerminalBase64PreservesSplitUTF8` and `TestTerminalDetachedSessionReattaches` pass. | `internal/gateway/terminal/manager.go`, `internal/gateway/methods/schema_terminal.go`, `cmd/metiqd/control_rpc_terminal_attach.go` | W9.1 | M |
| W9.3 | Talk relay contract. | `talk.catalog` lists the registered realtime and transcription providers; `talk.session.create` returns `inputAudio` and `outputAudio` descriptors, and a provider without one is not offered; relay `endTurn` commits provider input; `TestTalkCatalogListsRegisteredProviders` and `TestTalkSessionDeclaresAudioFormat` pass against fake provider bridges, with no live provider call in CI. | `cmd/metiqd/control_rpc_talk.go`, `internal/gateway/talk/session.go`, `internal/gateway/talk/catalog.go`, `internal/gateway/methods/schema_talk.go`, `internal/realtimevoice/`, `internal/realtimestt/` | W9.1 | M |
| W9.4 | Worktree status and diff. | `worktrees.status` and `worktrees.diff` are registered and advertised; the directory comes only from the managed record; replies are bounded and paged, and binary files are reported, not sent; the agent Git tools behave as before; `TestWorktreeDiffBoundedAndPathConfined` passes. | `internal/gateway/worktrees/service.go`, `internal/gateway/methods/schema_worktrees.go`, `cmd/metiqd/control_rpc_workspace_surface.go`, `internal/agent/toolbuiltin/system_git.go` | W9.1 | M |
| W9.5 | Memory browse and write; canvas delete event. | `memory.list` pages in a stable order under the `memory.get` access checks; `memory.put` writes through the atomic update path of MG1.3, records operator provenance and supersedes rather than rewrites; the baseline uses default lineage order, summary rows and the atomic put ID/previous-ID contract, without requiring recent order, historical reads or graph detail; use the gateway v4 client contract for the implemented fields; `canvas.deleted` is emitted and gated like `canvas.get`; `TestMemoryPutSupersedes`, `TestMemoryListHonoursPrivateScope` and `TestCanvasDeleteEmitsEvent` pass. | `cmd/metiqd/control_rpc_memory_provider.go`, `cmd/metiqd/control_rpc_ops.go`, `internal/gateway/methods/schema_common.go`, `cmd/metiqd/control_rpc_nodes.go`, `internal/gateway/ws/event_bus.go` | W9.1, MG1.3 of the memory graph plan (`swarmstr-pus4r.3`) | M |
| W9.6 | Web component host. Three platforms. | One host type per platform wraps the engine and enforces every DD8 isolation rule; the engine is optional and its absence shows surfaces as unavailable; the four DD8 web component tests pass on each engine; keyboard and screen-reader passes are recorded. | `apps/linux/src/app/webview-host.c`, `apps/macos/Sources/MetiqApp/WebComponentHost.swift`, `apps/windows/Metiq.App/Platform/WebComponentHost.cs`, `apps/linux/meson_options.txt` | W5.1–W5.3, W9.1 | L |
| W9.7 | Canvas, board web widgets and HTML previews. Three platforms. | Canvases list, open and refresh on `canvas.update` and `canvas.deleted`; `markdown` and `json` render natively and `html` in a script-disabled web component; board `canvas-doc` and `html` widgets render, with the frame bridge verifying its sender; `sessions.files.preview` HTML and HTML artifacts open script-disabled; `BoardFrameBridgeRejectsForeignFrame` passes. | `surfaces/canvas.*` on each platform, `surfaces/{tasks, library}.*` | W7.5, W7.6, W9.5, W9.6 | L |
| W9.8 | MCP app views. Three platforms. | An `mcp.app.view` loads in a web component with network denied; the host bridge maps app requests to the handle-scoped `mcp.app.*` methods; a read-only view cannot call a tool or update model context; a tool call that needs approval appears in the approval inbox; expiry closes the view; `McpAppReadOnlyViewCannotCallTool` passes. | `surfaces/{chat, capabilities}.*`, the web component host files | W6.5, W7.3, W9.6 | L |
| W9.9 | Terminal pane and the `workspace` section. Three platforms. | The tenth section routes on every platform; a terminal emulator widget chosen by evaluation is fed by the `base64` stream over a dedicated connection on Linux and macOS; on Windows the pane ships only when a native control has qualified, with no web view fallback, and otherwise the manifest records the exception while worktrees and review still work; input, resize, upload, reattach after reconnect and the replay-gap marker work; the pane labels host and user and confirms the first remote open; a daemon without the encoding shows the terminal as unavailable; `TerminalFloodDoesNotDropChat` and `TerminalReplayGapIsMarked` pass; the manual terminal checks of G9 are recorded. | `surfaces/workspace.*` on each platform, `apps/linux/meson.build`, `apps/macos/Package.swift`, `apps/windows/Packages/` | W5.1–W5.3, W9.2 | L |
| W9.10 | Worktrees and review. Three platforms. | Worktrees list with status; admin create, remove, restore and garbage-collect, each confirmed; a per-file unified diff with highlighting and paging; a session Changes tab from `sessions.files.list`, labelled as touched files; the pane has no write action; `ReviewPaneHasNoWriteAction` passes. | `surfaces/workspace.*`, `surfaces/chat.*` | W6.5, W9.4, W9.9 | L |
| W9.11 | Voice and talk. Three platforms. | Talk mode in chat and Quick Entry over `talk.session.*` on a dedicated connection; capture with echo cancellation, conversion to the declared format, chunked send and streamed playback; barge-in flushes playback; push-to-talk; read-aloud through `talk.speak`; microphone permission at first use; no audio on disk; `TalkBargeInFlushesPlayback` and `TalkAudioNeverPersisted` pass; the manual audio checks of G9 are recorded per platform. | `apps/linux/src/app/audio.c`, `apps/macos/Sources/MetiqApp/AudioEngine.swift`, `apps/windows/Metiq.App/Platform/AudioEngine.cs`, `surfaces/voice.*` | W6.5, W8.4, W9.3 | XL |
| W9.12 | Wake word. Three platforms. | On every platform an on-device detector, chosen by evaluation, opens talk mode on the wake phrase and calls `wake`; no audio leaves the machine before detection; it is off by default, shows a listening indicator and stops while the screen is locked; a bundled keyword-spotting model, where used, sits in a self-contained package with its licence; `WakeWordAudioStaysOnDevice` and `WakeWordStopsWhenLocked` pass; the manual false-accept and miss checks of G9 are recorded. | `surfaces/voice.*`, `apps/linux/subprojects/`, `apps/macos/Packages/`, `apps/windows/Packages/` | W9.11 | L |
| W9.13 | Memory browser and editor. Three platforms. | Search, browse by scope, type and tag, current-record text through `memory.get` and browse summaries, status, and standing intents; no graph or version-chain read is required; admin add and edit through `memory.put`; forget after a named confirmation; nothing cached offline; the browser needs only what W9.5 delivers, and the recent view, version history and in-place pin arrive in W10.3; `MemoryForgetRequiresConfirmation` passes. | `surfaces/memory.*` on each platform, `surfaces/library.*` | W7.6, W9.5 | L |
| W9.G | Close gate G9. | Every test and manual check in the G9 row of §6 is recorded as passed on all three platforms, and every phase 9 row has its component evaluation attached. | §6 | W9.1–W9.13 | M |

### Phase 10 — Memory graph (G10)

Use the [implemented gateway contract](../protocols/gateway-v4-client-contract.md#memory-graph-and-replication).
Gateway graph reads have connection-local cursors; agent `memory_graph`
does not. The tool returns one bounded response with `truncated` and
observed omitted counts. Narrow the root, depth, link kinds or filters to
read again, not by sending a cursor. This does not add a Phase 9 dependency.

**Memory contract gate: MG-C passed 2026-12-26 at `1bb07e34`** (bead `swarmstr-pus4r.31`). The v4 schema, `traces/memory-graph.jsonl` and the contract fixtures, `memory.sync.*` included, are frozen at that commit; W10.2, W10.3 and W10.4 build against it. Evidence: the real-daemon contract tests, the §6 fixture-relay cases and race matrix, and the [gate audit](../reviews/metiq-memory-graph-nostr-protocol-audit-gate-2026-12-26.md). A later change to this contract must be carried into these rows.

| ID | Goal | Done when | Key files | Deps | Size |
|---|---|---|---|---|---|
| W10.1 | Memory relation model: daemon plan and epic. | A plan under `docs/plans/`, produced with its own seam mapping and design critique, meets every DD9 requirement for the memory graph. It fixes the link types, direction and provenance; whether subjects and concept tags become nodes; storage and migration in every memory backend; how agents, curation and maintenance create links; the access rules; and the gateway methods and event. Its Beads epic exists, with a contract gate this plan can depend on. | `docs/plans/metiq-memory-graph-2026-12-24.md` (written 2026-12-24; the amendments it asked of this plan were applied the same day), `internal/memory/`, `internal/memory/record.go` | none | M |
| W10.2 | Memory graph editor. Three platforms. | The Memory tab gains a graph view fed by the bounded graph read; it filters by link type, scope and tag, opens record detail, and lets an admin add and remove links; edges to records the caller cannot see are absent; large neighbourhoods page via `memory.graph.get`, and the evidence panel pages admitted items via `memory.graph.link.evidence` rather than using the preview as a full list; discard stale cursors and restart the read; the graph component is chosen by evaluation and any new component sits in nostrc or a package; `MemoryGraphHidesEdgeToInvisibleRecord`, `MemoryGraphPagesLargeNeighbourhood`, `MemoryLinkRequiresAdmin` and `MemoryLinkEditSupersedesNotRewrites` pass. | `surfaces/memory.*` on each platform, `apps/linux/subprojects/`, `apps/macos/Packages/`, `apps/windows/Packages/` | W9.13, the contract gate of the W10.1 epic (`swarmstr-pus4r.31`) | L |
| W10.3 | Memory browser on the graph contract. Three platforms. | The list shows newest first through `order: "recent"`, subscribes to value-free `memory.changed`, discards cursors and re-reads on invalidation, staleness or reconnect, and says when the view is truncated; the detail and version-chain views use `memory.graph.get` with a record or lineage root and `history: true`; `memory.get` reads text, using `history: true` only for a selected historical version; pinning and unpinning change in place and add no version; opening the current version from a superseded reference resolves the lineage head first; `MemoryRecentViewRefreshesOnChange` and `MemoryPinTogglesInPlace` pass. | `surfaces/memory.*` on each platform | W9.13, the contract gate of the W10.1 epic (`swarmstr-pus4r.31`) | M |
| W10.4 | Adding a device for memory sync. Three platforms. | Connecting to a signer works with a pasted `bunker://` URI and with a `nostrconnect://` QR code the app shows, and the app opens the signer's approval page when the `memory.sync.pairing` event carries one; for a key copy, the source shows the QR code from `memory.sync.pair.start` and then the six-digit code from the event, with no polling, and the new device scans the QR code or takes a pasted URI, shows its code and sends the operator's answer and passphrase; events are matched to the initiating connection and operation ID; show the chosen `relays`, handle `authorize`/`authUrl`, `compare`/`code`, terminal `state` and `reason`, and disclose `ignoredOffers` when present; a mismatch or expiry ends the copy with a plain message and an unknown outcome asks the operator to check the destination; the key copy is offered only when the daemon reports a local key; sync status shows the key holder, relay health, counts, and the reason when the device is read-only or sync is off; the list of key copies is shown; removal explains signer-side revocation, unconfirmed logout, retained local memory and non-revocable key copies; the app never acts as a signer, and the passphrase is never stored or logged; the QR renderer and scanner are chosen by evaluation and any new component sits in nostrc or a package; `MemoryPairingShowsCodeBeforeTransfer` and `MemoryPairingAbortsOnMismatch` pass. | `surfaces/memory.*` and `surfaces/settings.*` on each platform, `apps/linux/subprojects/`, `apps/macos/Packages/`, `apps/windows/Packages/` | W9.13, the contract gate of the W10.1 epic (`swarmstr-pus4r.31`) | L |
| W10.G | Close gate G10. | Every test and manual check in the G10 row of §6 is recorded as passed on all three platforms. | §6 | W10.1–W10.4 | S |

## 8. Dependency graph

```
G1 ──┬── Phase 2 (setup, doctor, Windows task) ───────────────┐
     ├── Phase 3 (config, tasks, roles, channel health) ──┐   │
     ├── Phase 4 (chat.submit, cache policy) ──┐          │   │
     └── Phase 5 (three shells, wss, FIPS*) ───┼──────────┼───┤
                                               ▼          ▼   │
                                   Phase 6 (store, outbox,    │
                                   chat)   Phase 7 (settings, │
                                               │   planning)  │
                                               └──────┬───────┘
                                                      ▼
                                   Phase 8 (onboarding, OS, release**)

Phases 5, 6, 7 ── Phase 9 (voice, terminal, review, web content, memory)
                  runs beside Phase 8; only W9.11 needs W8.4
                        │
                        ▼
                  Phase 10 (memory graph), also waits on the memory epic
```

\* `fips` profiles additionally wait on `swarmstr-j62i.38`. \*\* Signed release additionally waits on `swarmstr-j62i.49`, `.50`, `.51`.

Phases 2, 3, 4 and 5 can run in parallel after G1. W5.3 (Windows foundation) is the longest item on the critical path. Three rows cross phases: W6.4 needs W3.2 and W3.4, W7.5 needs the chat workspace's subagent controls from W6.5, and W7.7 closes the pending-edit feature once the settings and task editors exist. Windows implements `wss` profiles inside W5.3, so Linux and macOS (W5.4) do not wait for it; the parity rule is enforced at G5, not by row order.

Phase 9 starts with W9.1 as soon as the manifest exists (W1.2). Its four daemon rows (W9.2–W9.5) need only W9.1 and can run beside phases 2 to 7, except that W9.5 also waits for the atomic update of the memory graph plan (MG1.3). Its client rows wait for the shells, the chat workspace and the management pages. Phase 9 does not block G8: one row, W9.11, borrows the shortcut registration of W8.4. W5.7 needs only W1.1 and can start early; W5.8 follows it and the macOS shell, and W5.9 follows it and the Windows foundation.

Phase 10 has four rows. W10.1 has no dependency and its plan is written. W10.2, W10.3 and W10.4 wait for the memory tab (W9.13) and for the contract gate of the epic W10.1 creates; the daemon work between them is tracked in that epic, not here. Neither phase 9 nor phase 10 blocks G8.

## 9. Changes from the planning export

The generated draft was integrated in full. These are the deliberate differences. The first group comes from the user's decisions and the UX bar; the second from the design critique (`docs/reviews/metiq-desktop-app-plan-critique-2026-12-24.md`), each item checked against the code before it was applied. Two further tables below come from the user's two review rounds on the complete draft.

| Change | Reason |
|---|---|
| Decisions renumbered D1–D7 → DD1–DD7. | Avoids collision with Dec-D1–D10, which this plan cites. |
| Pending edits added (DD4, W6.4, W7.7). The draft made configuration and task edits online-only. | The chosen offline option covers composing edits offline. Field assignments are conditional (`baseHash`, `expected_revision`) and idempotent, so they can be held and reconciled without a receipt store. Edits are never applied without a user action. |
| Offline storage is preselected on for the desktop-managed local instance. The draft described the cache as opt-in. | The user chose offline-first, and that instance's transcripts already sit on the same disk under the same OS user. Every other profile keeps an explicit choice, because `local` only means loopback and remote profiles carry the revocation-visibility tradeoff. |
| A future Windows Nostr adapter prefers nostrc's C libraries, subject to a DLL and ABI qualification. The draft said Windows uses no nostrc library and left the adapter's implementation open. **Superseded by the review round below.** | The user asked that nostrc primitives be reused rather than reimplemented. The adapter itself stays a non-goal, and gateway features need no Nostr code on Windows. |
| Usage summary placed in `overview`; command palette added to the shell. | Both are in the stated UX bar (OpenClaw usage and Cmd/Ctrl+K; Hermes session search), and `usage.status` / `usage.cost` already exist. |
| Scaffold gap "send idempotency on `chat.send`" restated as "no receipted admission for a local turn". | The composers call `agent` (`controller.c:678`, `AppStore.swift:346`), not `chat.send`. |
| Cache policy named as an explicit W4.3 deliverable. | The draft required a positive server cache-policy decision and a test for it, but did not give the field a work item. |
| Non-goals listed. | The draft implied them by omission. |
| Eight work items expanded to 41 work rows plus eight gate-closure rows (59 and ten after the two review rounds; 61 and ten after the memory graph amendments). | The draft asked for one Beads issue per row; each original row was an epic. The gate-closure rows keep every gate item owned by an issue. |
| Desktop config saves defer restarts through a new `restart` field, with an explicit **Restart Daemon** action. The draft said "do not restart automatically". | Every commit path queues a restart itself (`cmd/metiqd/control_rpc_config.go:82`, `cmd/metiqd/main.go:8453-8466`), so the draft's rule could not hold without a contract change. |
| The setup handoff gained a second frame and pipe-close shutdown. | The setup process continues into normal startup after activation, and its listener serves only `setup.*` (`cmd/metiqd/first_run_onboarding.go:137-177`), so the draft's "pair, then shut down" had no endpoint. |
| `chat.submit.agentId` is an assertion; unknown sessions are rejected; the claim assigns the run ID; transcript correlation moved from W4.3 to W4.2. | The `agent` handler ignores a requested agent, has a stateless branch, and uses in-memory timestamp run IDs (`cmd/metiqd/control_rpc_agents.go:47-60,90-91,98-107`). |
| "Explicit state location" removed from DD3. | The state directory derives from the home directory; only supervised mode has `--service-home`. |
| Reconnect has no attempt limit and resets on network-change events. | macOS stops after six attempts (`apps/macos/Sources/MetiqKit/GatewayConnection.swift:173-192`), which would strand a queued outbox. |
| Pending edits need cached `configSchema` and `agents` snapshots, allow one row per target, and require offline storage; W6.4 was split into store (W6.4) and UI (W7.7). | The first version could not render a form offline and depended on editors that arrive in phase 7. |
| nostrc modules are linked only by a row with a named consumer; the SQLite minimum is pinned and checked; the receipt quota and tombstones are defined; the provider check is cancellable. | Each was under-specified in the draft. |

**Review round (2026-12-24).** Changes directed by the user after reading the first complete draft, and their consequences.

| Change | Reason |
|---|---|
| The "no web view" rule is replaced by DD8: a web view is allowed as an isolated component and never as the primary toolkit. | User direction. Every platform has a working web view integration; the concern is a web view becoming the default for implementers, not its use for web content. |
| A component sourcing order and a recorded evaluation are required for every UI row (DD8), with a per-platform shortlist. `AGENTS.md` and a policy document carry the rule (W1.4). | User direction: always investigate native widget toolkits thoroughly before a from-scratch implementation. |
| The Nostr rule is now nostrc on Linux and a qualified platform-native library on macOS and Windows (DD1, W5.7, W5.8). | The first draft did not evaluate platform libraries at all. The macOS app's hand-written protocol code is the kind of reimplementation the original instruction ruled out. |
| Voice and talk, an embedded terminal, worktree and Git review, Canvas, and memory moved from non-goals to phase 9 (DD9, W9.1–W9.13, G9). | They were cut only because the request's feature list did not name them. Both reference apps have them. |
| Board `html` frames, MCP app views and HTML previews are in phase 9 (W9.7, W9.8). This is an addition the user did not ask for by name. | The first draft excluded contributed UI because it had no web view. With DD8 that reason is gone, the daemon already has a ticket and CSP model for board frames, and Canvas shares the same host. Kept by decision in the second round. |
| Six daemon contract additions (DD9). | Each closes a gap found by tracing the handlers: the terminal stream is not byte-preserving and dies with its connection; talk sessions declare no audio format; worktrees have no status or diff; memory has no operator list or write; canvas deletion is silent. |
| "Memory graph editor" is delivered as a browser, an editor and a relations view over supersession links. **Superseded in the second round.** | The memory record model has no other edge type (`internal/memory/record.go:109-110`). |
| A tenth section, `workspace`, is added in phase 9. | Terminal, worktrees and review have no natural home in the nine sections. |
| W6.1 must evaluate SQLCipher against row-level AEAD. **Superseded in the second round.** | A consequence of the sourcing rule: hand-written row encryption is a from-scratch component where a maintained one exists. |
| `talk.client.*` direct WebRTC and Git write actions are named as non-goals. | Each would need a new native stack or a new privilege that the gateway relay and the read-only pane avoid. |

**Second review round (2026-12-24).** The user's answers to the first round's open questions, and one new rule.

| Change | Reason |
|---|---|
| A Windows NIP-46 signer and relay-chat adapter is in scope (W5.9, G5). | User decision. The library W5.7 qualifies now has a consumer on Windows. |
| Board frames and MCP app views stay in phase 9. | User decision. |
| The first signed release does not wait for phases 9 and 10. | User decision. |
| The Windows terminal has no web view fallback. It waits for a native control and is a recorded platform exception until then (DD8, DD9, W9.9). | User decision. Extraction of the Windows Terminal control is the leading candidate under the new sourcing rule. |
| A richer memory model is wanted. Phase 10 is added: W10.1 produces a daemon plan and epic for typed links between records, and W10.2 builds the graph editor on it. The relations view left W9.13. | User decision. The model touches several storage backends and the agent memory tools, which this plan did not map, so it is planned separately and kept out of G9. |
| The memory graph plan was written and its amendments applied. W10.1 no longer depends on W9.5. W9.5 waits for MG1.3 of that plan, drops "the existing store path" and takes that plan's request shapes (`scopes`, `types`, `tags` as lists; `id` in place of `supersedes`). Two rows were added: W10.3 moves the browser onto the graph contract, and W10.4 adds a device for memory sync, by a signer connection or a key copy. G10 gains their four tests and a pairing check. | User decisions on the memory graph plan. Today's update path overwrites the old text, so W9.5 cannot keep its promise before MG1.3. The browser uplift and pairing sit in phase 10 so that phase 9 waits for one row of the memory epic, not for all of it. |
| DD4 uses SQLCipher whole-file encryption on all three platforms. Row-level AEAD is rejected, and the table definitions lose their per-column encryption. | User decision. |
| Wake word is required on all three platforms and is part of G9 (W9.12). | User decision, read as "required everywhere". Detection stays on the device. |
| DD8 gains a weighing step and a destination rule. When the choice is a web view or a substandard or deprecated widget, the row weighs extraction from a working application, reimplementation and a new implementation. Anything built goes into nostrc (`nostr-gtk`, `nostr-gobject`) or a self-contained package that can be offered upstream. | User direction. |

**Desktop audit amendments (2026-12-25).**

| Change | Reason |
|---|---|
| W8.2: `setup.detect` covers pre-seal resume. After seal, the wizard identifies its instance by the app-local activation marker plus the sealed identity, resumes via `--desktop-resume`, and pairs through the signed-device loopback `device.pair.code` flow. | The setup listener is gone after sealing; resume must not reopen the pre-identity surface. |
| DD8: `grotto-panels-0` is an exception to the pkg-config/no-wrap rule. Consume it through a Meson wrap pinned to an exact commit and archive checksum. Link it statically with whole-archive semantics so the GResource constructor is retained. | The pinned nostrc build does not install this library. |

## 10. Open questions

1. **Windows toolkit.** This plan reads "fully native" as WinUI 3 in C#. The review rounds named a C# library for Windows and each platform's own web view, which fits that reading, so it is treated as settled unless corrected. It still blocks W5.3.
2. **Pending edits: review or auto-apply.** DD4 always asks before applying an offline edit. Should an edit whose base is unchanged apply automatically on reconnect?
3. **Offline storage for profiles the app does not manage.** Is an explicit, unselected choice right for remote and non-managed local profiles, or should it default on there too?
4. **Users versus devices.** Role ceilings resolve by authenticated subject, which is one paired device. This plan maps one device to one user row, as today. If one person's several devices must share a user profile, a linking flow and its approver have to be designed before W3.6 and W7.4.
5. **Role ceilings versus isolation.** DD5 enforces roles as scope ceilings and states that hard isolation needs separate daemons. If multi-tenant must mean per-user isolation of sessions, secrets and memory inside one daemon, that is a separate daemon plan.
6. **Release owner** (inherited from the December plan, `swarmstr-j62i.49`). Still blocks W8.5.
7. **Minimum Windows version and architecture set.** Not fixed by any evidence gathered here; needed before W5.3 pins the Windows App SDK version. It also decides whether the WASAPI echo-cancellation control is available for W9.11.
8. **Interactive canvases.** HTML canvases render with scripts disabled, as the Web UI does. Should the daemon gain a way to declare a canvas interactive?
9. **Wake word scope.** "Required" is read here as required on all three platforms for G9. Still needed before W9.12 picks a detector: the wake phrase, whether users can change it, and which languages must work.
10. **Windows terminal and G9.** As written, G9 closes with the Windows terminal recorded as an exception if no native control has qualified. If G9 should instead wait for it, W9.G gains that condition.

**Resolved on 2026-12-24.** A Windows signer and relay-chat adapter is in scope (W5.9). Board frames and MCP app views stay in phase 9. The first release does not wait for phases 9 and 10. The Windows terminal has no web view fallback. A richer memory model is wanted (phase 10). The store uses bundled SQLCipher. Wake word is required. The memory graph plan is written, and its amendments are applied in W9.5, W9.13, W10.1, W10.3 and W10.4.

## 11. References

- `docs/plans/metiq-parity-native-2026-12-17.md` (Dec-D1–D10, Phases 6–8, Appendix A)
- `docs/clients/native-app-state.md`, `docs/clients/linux-app-manual-checklist.md`, `docs/clients/macos-app-manual-checklist.md`
- `docs/protocols/gateway-v4-client-contract.md`, `docs/protocols/schema/gateway-v4/`, `docs/protocols/nostr-event-driven-guide.md`, `docs/parity/protocol-v4-chat-streaming.md`
- `docs/investigations/native-client-core-go-vs-nostrc-2026-12-18.md`
- `docs/gateway/multiple-gateways.md`, `docs/gateway/remote.md`, `docs/gateway/pairing.md`, `docs/gateway/nostr-control.md`, `docs/security/pre-identity-onboarding.md`, `docs/daemon-service.md`, `docs/platforms/windows.md`
- `docs/plan/task-autonomy-implementation-plan.md`, `docs/plan/active-run-steering-architecture.md`
- `apps/linux/README.md`, `apps/macos/README.md`, `internal/webui/` (the functional reference for native surfaces)
- Reference checkouts: `openclaw` (`6462ce248`), `hermes-agent-main`, `nostrc` (`/Users/bizarro/Documents/Projects/nostrc`)
- Windows: https://learn.microsoft.com/en-us/windows/apps/windows-app-sdk/downloads , https://learn.microsoft.com/windows/apps/develop/notifications/app-notifications/app-notifications-quickstart , https://learn.microsoft.com/en-us/windows/msix/app-installer/update-settings , https://learn.microsoft.com/en-us/windows/win32/shell/taskbar , https://www.gtk.org/docs/installations/windows/
- macOS: https://developer.apple.com/documentation/swiftui/menubarextra , https://developer.apple.com/documentation/servicemanagement/smappservice , https://developer.apple.com/documentation/usernotifications/handling-notifications-and-notification-related-actions , https://sparkle-project.org/documentation/ , https://github.com/groue/GRDB.swift
- Linux: https://flatpak.github.io/xdg-desktop-portal/docs/doc-org.freedesktop.portal.Background.html , https://docs.gtk.org/gio/class.Notification.html
- SQLite WAL: https://sqlite.org/wal.html
- Nostr libraries (read 2026-12-24; confirm in W5.7): https://github.com/yysskk/swift-nostr , https://github.com/nostrdevkit/nostr-sdk-swift , https://github.com/nostr-sdk/nostr-sdk-ios , https://www.nuget.org/packages/Nostr.Sdk , https://github.com/Kukks/NNostr , https://github.com/Marfusios/nostr-client , https://cure53.de/audit-report_nip44-implementations.pdf
- Terminal: https://gnome.pages.gitlab.gnome.org/vte/gtk4/method.Terminal.feed.html , https://github.com/migueldeicaza/SwiftTerm , https://www.nuget.org/packages/EasyWindowsTerminalControl.WinUI/ , https://github.com/microsoft/terminal , https://github.com/microsoft/terminal/issues/6999
- Web views: https://webkitgtk.org/reference/webkitgtk/stable/ , https://developer.apple.com/documentation/webkit/wkwebview , https://learn.microsoft.com/en-us/microsoft-edge/webview2/platforms/winui3-windows-app-sdk
- Text, source and diff: https://github.com/mity/md4c , https://github.com/gonzalezreal/textual , https://www.nuget.org/packages/CommunityToolkit.Labs.WinUI.Controls.MarkdownTextBlock/ , https://github.com/CodeEditApp/CodeEditSourceEditor , https://www.nuget.org/packages/WinUIEdit , https://github.com/microsoft/monaco-editor
- Audio and wake word: https://gstreamer.freedesktop.org/documentation/webrtcdsp/webrtcdsp.html , https://developer.apple.com/documentation/avfaudio/avaudioionode/setvoiceprocessingenabled(_:) , https://learn.microsoft.com/en-us/windows/win32/api/audioclient/nn-audioclient-iacousticechocancellationcontrol , https://github.com/k2-fsa/sherpa-onnx
- Graph, charts and shortcuts: https://graphviz.org/ , https://github.com/swiftgraphs/Grape , https://github.com/microsoft/automatic-graph-layout , https://developer.apple.com/documentation/charts , https://www.nuget.org/packages/LiveChartsCore.SkiaSharpView.WinUI , https://flatpak.github.io/xdg-desktop-portal/docs/doc-org.freedesktop.portal.GlobalShortcuts.html , https://github.com/sindresorhus/KeyboardShortcuts
- Encrypted SQLite: https://github.com/sqlcipher/sqlcipher , https://learn.microsoft.com/en-us/dotnet/standard/data/sqlite/custom-versions
