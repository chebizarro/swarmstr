# W6.5 native chat workspace evidence

Bead: `swarmstr-5v4ua.36`. **Native implementation and automated evidence; not an interactive G6 pass.**

## DD8 component evaluation

| Platform | Toolkit selection | Boundary |
| --- | --- | --- |
| Linux | GTK 4 `GtkListView`, `GtkStringList`, `GtkNoSelection`, `GtkExpander`, `GtkFileDialog`, and wrapping selectable `GtkLabel`; libadwaita `AdwClamp` bounds the chat surface. | The native list owns its scroll viewport. Auxiliary stream/outbox/inbox controls are composed separately. Plain text only; no remote media loads and no web view. |
| macOS | SwiftUI `ScrollView`, `LazyVStack`, `ScrollPosition`, `DisclosureGroup`, and AppKit `NSOpenPanel` / `NSSavePanel`. | Uses daemon entry IDs when sent and retains the first terminal tool event per turn/call key. No new renderer, web component, or transcript cache. |
| Windows | WinUI 3 `ListView` with `ItemsStackPanel` and an observable data source, `Expander` for live cards, the HWND-initialized `FileOpenPicker`, and the Win32 common Save As dialog. | Maintains list item identities across prepend. [WinAppSDK 1.8's save picker creates an empty destination](https://learn.microsoft.com/en-us/windows/apps/windows-app-sdk/release-notes/windows-app-sdk-2-0); the [Win32 no-test-create flag](https://learn.microsoft.com/en-us/windows/win32/api/commdlg/ns-commdlg-openfilenamew) keeps file creation at the app's fenced commit step. No WebView2 dependency. |

At nostrc `e56af6891c4337e0f78ed6327a5d5f6afefbe2de`, `nostr-gtk/include/nostr-gtk-1.0/gn-markdown-pango.h` exposes `gn_markdown_pango_from_text`, a suitable I/O-free, host-text API. It is not blocked on needing a Nostr event. The static link is unresolved: `nostr-gtk/CMakeLists.txt` defines `nostr_gtk_portable` unconditionally as `SHARED` and `nostr-gtk-1.0.pc` has a public dependency on `nostr-gtk-portable-1.0`. Simply flipping `BUILD_NOSTR_GTK` would not satisfy Dec-D5. No package flags, dynamic dependency, upstream pin, or manifest qualification were changed. At the pin, `nostr-gtk/CMakeLists.txt:225` explicitly passes `SHARED`, `:287` leaves only the full widget target to the default, and `:290` publicly links the portable target. Lines 520 and 539 propagate the portable dependency through the installed `.pc` files. Thus the release script’s `-DBUILD_SHARED_LIBS=OFF` cannot select a static variant of the portable renderer.

Minimal upstream change: make `nostr_gtk_portable` honor `BUILD_SHARED_LIBS` (or add a selectable static target with the same exported API); in the static branch, propagate its archive dependencies instead of relying on symbols from a DSO/executable. Keep the shared/GIR path intact. Install the portable archive and update the pkg-config/CMake link interface as needed so `pkg-config --static --libs nostr-gtk-1.0` resolves all dependencies. Verify a standalone static consumer of `gn_markdown_pango_from_text` and the installed app’s dynamic dependency table, then bump the pin and ship attribution. Until then the GTK app keeps native text. The upstream follow-up is `swarmstr-u39hb`.

## DD6 coverage

| Clause | Evidence / disposition |
| --- | --- |
| Virtualized timeline, anchor, follow latest | GTK uses a directly scrolled `GtkListView`; macOS uses stable IDs and stops auto-follow when the reader scrolls away; WinUI updates the list incrementally. Interactive scroll fidelity is unqualified. The GTK model smoke asserts pointer identity across prepend; this is not an interactive viewport measurement. |
| Tool cards and persisted activity | GTK, SwiftUI and WinUI render expandable live `tool.start/progress/result/error` cards behind `tool-activity`. Per-turn call identities prevent collisions and terminal events are not overwritten by late progress. History displays persisted tool call receipts from the matching tool rows; it does not infer or reconstruct historical output. |
| Gated reasoning | All three clients show collapsed, ephemeral reasoning tied to an observed live run and provider turn. Uncorrelated deltas are ignored; oversized streams are marked truncated rather than joined across dropped content. A paired-client run against a source-built daemon established the `v0.1.0-alpha.11.w65` minimum. |
| Targeted steering | All three clients use `sessions.steerTarget` to resolve the selected active run and send its exact target to `sessions.steerActive`. A finished target shows “Run already finished” without clearing the draft. This admits text at a daemon-controlled safe point. `chat.steerNow` operates on an already queued input ID, not the observed run ID; the clients do not use it to submit text or fall back to untargeted `sessions.steer`. Native reducer fixtures and the source-built daemon race are separate evidence from interactive UI testing. |
| Agent/model controls | All three clients retain the W7.4 agent picker and add gated session overrides. The native model picker uses `models.list`; model and thinking overrides use admin-scoped `sessions.patch` and take effect on subsequent managed turns. An inherited model and unchanged settings are distinct choices. |
| Online attachments | `GtkFileDialog`, `NSOpenPanel` and WinUI `FileOpenPicker` select one inline image per send with the text draft. Pickers are online only and use daemon-advertised byte and MIME limits; image sanitation and pixel limits remain enforced during managed admission. Local paths are never sent or queued offline. PDF, audio and remote URLs remain unavailable. |
| Artifact downloads | Native save dialogs on GTK, SwiftUI and WinUI reuse the qualified artifact-library gate. Decode checks identity, base64 and byte count before writing; selection/connection changes invalidate outstanding saves. Cancellation before the commit step does not replace an existing file. Interactive cancellation is unverified. |
| Approvals, plugin approvals, questions and operator input | GTK, SwiftUI and WinUI provide native execution and plugin approvals, question answers, and operator input. Decisions recheck the daemon row and use only the corresponding daemon resolver. Notifications do not decide requests. Operator input supports skill warnings, MCP link consent without automatic navigation, and supported scalar form fields. |
| Feature gates and live qualification | Existing history, tool, reasoning and artifact qualifications are retained. `targeted-steering`, `session-controls`, `attachments`, `plugin-approvals` and `operator-input` require the paired source-built `v0.1.0-alpha.11.w65.3` gateway contract. The generated tables and clients use those gates; wire qualification does not imply interactive desktop validation. |

## Manual checks

| Check | Linux | macOS | Windows |
| --- | --- | --- | --- |
| Long session and paging anchor, then scroll away during streaming | NOT RUN | NOT RUN | NOT RUN |
| Target finishes before steering is admitted | NOT RUN | NOT RUN | NOT RUN |
| Cancel an artifact download and inspect the destination | NOT RUN | NOT RUN | NOT RUN |
| Disconnect and reconnect mid-stream | NOT RUN | NOT RUN | NOT RUN |

Daemon handler, conformance and fixture checks are not substitutes for the manual cells. Windows SSH is non-interactive Session 0.

## Part 1 verification

On local `feature/desktop-app` base `d4d1c833`, before the Part 1 merge:

| Environment and command | Exit | Observed evidence |
| --- | ---: | --- |
| macOS: `swift test --build-system native --scratch-path ../../.w65-swift` from `apps/macos` | 0 | 65 Swift Testing cases and 7 XCTest cases passed. |
| macOS: `go build -o .w65-swift/metiqd ./cmd/metiqd` then `go test -count=1 -v -timeout=100s -run '^(TestLiveGatewayClientConformance\|TestTargetedSteeringAdmissionRetirementAndRecovery\|TestArtifactsRPCLifecycle)$' ./cmd/metiqd` | 0 | Swift conformance executable against source-built daemon; separate steering and artifact handler tests. |
| Debian 13 arm64 Docker: `meson setup /build /repo/apps/linux -Ddesktop=enabled`; `meson compile -C /build`; `xvfb-run -a meson test -C /build --print-errorlogs` | 0 each | App built; 8 Meson suites passed. Pinned nostrc and WebKitGTK lanes not exercised. |
| Same Docker lane: `go build -o /build/metiqd ./cmd/metiqd`; `dbus-run-session -- xvfb-run -a go test -count=1 -v -timeout=100s -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd` | 0 each | `METIQ_CONFORMANCE_DAEMON` and `METIQ_GTK_SMOKE` point to the source-built binaries. GTK smoke passed, including prepend item identity and provisional and terminal stream receipts. |
| Windows ARM64 VM: `powershell -NoProfile -ExecutionPolicy Bypass -File apps/windows/build-sqlcipher.ps1 -Amalgamation sqlite3.c -MsysPrefix C:/msys64/clangarm64 -Architecture arm64` | 0 | Built the native DLL from the repository's pinned SQLCipher amalgamation. |
| Windows ARM64 VM: `dotnet test apps/windows/Metiq.Tests -c Release -p:Platform=ARM64 -p:MetiqSqlCipherArch=arm64 -p:RestoreSources=https://api.nuget.org/v3/index.json --disable-build-servers -m:1` | 0 | 84 passed, none skipped. |
| Windows ARM64 VM: `dotnet build apps/windows/Metiq.App -c Release -r win-arm64 -p:Platform=ARM64 -p:MetiqSqlCipherArch=arm64 -p:RestoreSources=https://api.nuget.org/v3/index.json --disable-build-servers -m:1` | 0 | Built the WinUI app; no interactive launch. |

The first post-rebase GTK full build exited 1 because W7.4 added the agent argument to `select_session` without updating `tests/smoke.h`; the GTK smoke now explicitly uses its `main` fixture agent. The initial Windows restore under isolated `DOTNET_CLI_HOME` exited 1 (`NU1100`, no source configured); the successful commands above supply the package source explicitly. No qualification status was promoted as a result of the Part 1 checks.

## Continuation verification

The continuation rebases onto local `feature/desktop-app` at the Part 1 merge `fec04a35`.

### Correlated reasoning qualification

```sh
go build -ldflags='-X=main.version=v0.1.0-alpha.11.w65' -o "$absolute_daemon" ./cmd/metiqd
METIQ_CONFORMANCE_DAEMON="$absolute_daemon" METIQ_W65_REASONING=1 \
  go test -count=1 -v -timeout=100s -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd
```

Both exited 0. The paired operator first received a chat frame for the admitted run, then the provider's distinct reasoning delta with the same `session_key` and `run_id` and a nonempty provider `turn_id`. The first harness attempt (exit 1) proved the OpenAI-compatible agentic `ChatStream` adapter dropped reasoning that the non-agentic adapter already knew to parse. The fix routes that field through the ephemeral runtime event sink, not through the assistant transcript.

`go test -count=1 ./internal/agent ./internal/gateway/ws ./internal/gateway/protocol/contract` exited 0. Focused checks for `TestManagedAgentImages`, `TestTargetedSteeringAdmissionRetirementAndRecovery` and `TestArtifactsRPCLifecycle` exited 0. The separate source-built `METIQ_W76_LIVE=1` conformance pass exercised authorized artifact list, get and byte download (exit 0); it did not exercise any local file dialog. No attachment or steering feature was promoted.

### Native builds and tests

- Linux: `docker run --rm --init -v "$PWD":/src:ro -v /tmp/swarmstr-beads/linux-lane.sh:/lane.sh:ro metiq-linux-build:debian13 bash /lane.sh` exited 0. All 15 Meson suites passed, including relay-chat, signer and desktop-store lanes, then source-built daemon/GTK smoke printed `SMOKE-OK` and `LANE-OK`. The supplied lane does not build nostr-gtk.
- macOS: `swift test --build-system native` from `apps/macos` exited 0 (66 Swift Testing cases and 10 XCTest cases).
- Windows ARM64 VM: the same pinned SQLCipher DLL build, `dotnet test` and ARM64 `dotnet build` commands listed in Part 1 exited 0 on `5631ea90`; 91 tests passed and the app built without warnings. An intermediate run at `76b881e8` exited 1 for `LifecycleTests.QuitDrainsContexts` (`TaskCanceledException`); the app build passed in that run. No timeout or test assertion was changed. Each VM build used an isolated checkout, ran `dotnet build-server shutdown`, and removed its checkout. The Win32 dialog was compiled but not interactively launched from SSH Session 0.

## Part 3 verification

Rebased on `feature/desktop-app` at `d80b8ec2`, which includes the Part 2 merge `f1aeadb9`.

```sh
go build -ldflags='-X=main.version=v0.1.0-alpha.11.w65.3' -o "$absolute_daemon" ./cmd/metiqd
METIQ_CONFORMANCE_DAEMON="$absolute_daemon" METIQ_W65_STEERING=1 \
  METIQ_W65_ATTACHMENTS=1 METIQ_W65_CONTROLS=1 METIQ_W65_INBOX=1 \
  go test -count=1 -v -timeout=100s \
  -run '^(TestLiveGatewayClientConformance|TestDesktopOperatorInputLiveSocket|TestManagedAgentImages)$' ./cmd/metiqd
go test -count=1 ./internal/gateway/protocol/contract ./internal/store/state
```

All three commands exited 0. The macOS-hosted live harness retained the exact target while the fixture provider held the run open; after the daemon emitted terminal chat, the same target returned `stale_run` without a persisted input receipt. The three native fixture suites separately check that the finished-run reply is not a successful send. The live provider asserted the overridden model and normalized inline PNG; a subsequent `sessions.get` projected both saved overrides. The session journal test covers write failure and replay. The standalone harness exercised execution and plugin approvals, questions, and operator input listing; the separate in-process paired-WebSocket test exercised an operator input request and its resolution through the daemon's prompt owner. These are live protocol and fixture checks, not interactive dialog checks.

`go run ./internal/gateway/protocol/contract/cmd/desktop-features` regenerated all three clients and the capability table. Re-running the generator produced no diff.

- Linux: `docker run --rm --init -v "$PWD":/src:ro -v /tmp/swarmstr-beads/linux-lane.sh:/lane.sh:ro metiq-linux-build:debian13 bash /lane.sh` exited 0. All 15 Meson suites passed, followed by the live source-built GTK smoke (`SMOKE-OK`, `LANE-OK`).
- macOS: `swift test --build-system native` exited 0 with 67 Swift Testing tests and 10 XCTest cases.
- Windows ARM64 VM: the pinned SQLCipher build, `dotnet test` and ARM64 app build commands in Part 1 each exited 0. All 97 tests passed; the app built with zero warnings and zero errors. The VM checkout was removed after shutting down the build servers. SSH remained non-interactive.
- Native gate fixtures cover missing methods, missing scopes and server denial for the five newly qualified entries. No interactive click-through is claimed for the manual matrix above. The separate `QuitDrainsContexts` timeout (`swarmstr-9rq3x`) was not changed.
