# W6.5 native chat workspace evidence

Bead: `swarmstr-5v4ua.36`. **Partial; not a G6 pass.**

## DD8 component evaluation

| Platform | Toolkit selection | Boundary |
| --- | --- | --- |
| Linux | GTK 4 `GtkListView`, `GtkStringList`, `GtkNoSelection`, and wrapping selectable `GtkLabel`; libadwaita `AdwClamp` bounds the chat surface. | The native list owns its scroll viewport. Auxiliary stream/outbox/inbox controls are composed separately. Plain text only; no remote media loads and no web view. |
| macOS | SwiftUI `ScrollView`, `LazyVStack`, `ScrollPosition`, and `DisclosureGroup`. | Uses daemon entry IDs when sent and retains the first terminal tool event per turn/call key. No new renderer, web component, or transcript cache. |
| Windows | WinUI 3 `ListView` with `ItemsStackPanel` and an observable data source. | Maintains the existing item objects on prepend rather than replacing `ItemsSource`. Uses native wrapping selectable text. No WebView2 dependency. |

At nostrc `e56af6891c4337e0f78ed6327a5d5f6afefbe2de`, `nostr-gtk/include/nostr-gtk-1.0/gn-markdown-pango.h` exposes `gn_markdown_pango_from_text`, a suitable I/O-free, host-text API. It is not blocked on needing a Nostr event. The static link is unresolved: `nostr-gtk/CMakeLists.txt` defines `nostr_gtk_portable` unconditionally as `SHARED` and `nostr-gtk-1.0.pc` has a public dependency on `nostr-gtk-portable-1.0`. Simply flipping `BUILD_NOSTR_GTK` would not satisfy Dec-D5. No package flags, dynamic dependency, upstream pin, or manifest qualification were changed. At the pin, `nostr-gtk/CMakeLists.txt:225` explicitly passes `SHARED`, `:287` leaves only the full widget target to the default, and `:290` publicly links the portable target. Lines 520 and 539 propagate the portable dependency through the installed `.pc` files. Thus the release script’s `-DBUILD_SHARED_LIBS=OFF` cannot select a static variant of the portable renderer.

Minimal upstream change: make `nostr_gtk_portable` honor `BUILD_SHARED_LIBS` (or add a selectable static target with the same exported API); in the static branch, propagate its archive dependencies instead of relying on symbols from a DSO/executable. Keep the shared/GIR path intact. Install the portable archive and update the pkg-config/CMake link interface as needed so `pkg-config --static --libs nostr-gtk-1.0` resolves all dependencies. Verify a standalone static consumer of `gn_markdown_pango_from_text` and the installed app’s dynamic dependency table, then bump the pin and ship attribution. Until then the GTK app keeps native text.

## DD6 coverage

| Clause | Evidence / disposition |
| --- | --- |
| Virtualized timeline, anchor, follow latest | GTK uses a directly scrolled `GtkListView`; macOS uses stable IDs and stops auto-follow when the reader scrolls away; WinUI updates the list incrementally. Interactive scroll fidelity is unqualified. The GTK model smoke asserts pointer identity across prepend; this is not an interactive viewport measurement. |
| Tool cards and persisted activity | macOS renders live `tool.start/progress/result/error` as expandable cards, gated by `tool-activity`, keyed by turn and call and tied to the connection generation. macOS tests exercise late terminal events, wrong session, wrong generation and navigation reset. GTK/WinUI card parity and full persisted activity display are not implemented. |
| Gated reasoning | Not implemented; the `reasoning` manifest entry remains unqualified. |
| Targeted steering | Client controls not implemented. W1.1 shows that `sessions.steerActive` admits against the observed run; `chat.steerNow` consumes the pending input ID, not the run ID returned by `sessions.steerTarget`. Do not fall back to `sessions.steer`. The existing daemon handler test is not client race evidence. |
| Agent/model controls | Rebased on the W7.4 picker; preserved the bound-agent behavior. No W6.5 model or thinking controls. |
| Online attachments | Managed `agent` admission now accepts only bounded inline PNG/JPEG and sends normalized raster data to the provider. The original wire objects are discarded before launch. This does not add an audio/PDF sandbox or native pickers; the `attachments` feature remains unqualified. |
| Artifact downloads | Existing library/list/get/preview retained. No native save-and-cancel workflow. |
| Approvals, plugin approvals, questions and operator input | Existing inbox behavior retained. No new plugin-approval/operator-input UI; no assertion of inbox parity. |
| Feature gates and live qualification | Existing history/tool manifest gates retained. No new entries qualified and no claim of missing-method, missing-scope and server-denial test coverage for the incomplete controls. |

## Manual checks

| Check | Linux | macOS | Windows |
| --- | --- | --- | --- |
| Long session and paging anchor, then scroll away during streaming | NOT RUN | NOT RUN | NOT RUN |
| Target finishes before steering is admitted | NOT RUN | NOT RUN | NOT RUN |
| Cancel an artifact download and inspect the destination | NOT RUN | NOT RUN | NOT RUN |
| Disconnect and reconnect mid-stream | NOT RUN | NOT RUN | NOT RUN |

Daemon handler, conformance and fixture checks are not substitutes for the manual cells. Windows SSH is non-interactive Session 0.

## Verification

On local `feature/desktop-app` base `d4d1c833`, after rebase:

| Environment and command | Exit | Observed evidence |
| --- | ---: | --- |
| macOS: `swift test --build-system native --scratch-path ../../.w65-swift` from `apps/macos` | 0 | 65 Swift Testing cases and 7 XCTest cases passed. |
| macOS: `go build -o .w65-swift/metiqd ./cmd/metiqd` then `go test -count=1 -v -timeout=100s -run '^(TestLiveGatewayClientConformance\|TestTargetedSteeringAdmissionRetirementAndRecovery\|TestArtifactsRPCLifecycle)$' ./cmd/metiqd` | 0 | Swift conformance executable against source-built daemon; separate steering and artifact handler tests. |
| Debian 13 arm64 Docker: `meson setup /build /repo/apps/linux -Ddesktop=enabled`; `meson compile -C /build`; `xvfb-run -a meson test -C /build --print-errorlogs` | 0 each | App built; 8 Meson suites passed. Pinned nostrc and WebKitGTK lanes not exercised. |
| Same Docker lane: `go build -o /build/metiqd ./cmd/metiqd`; `dbus-run-session -- xvfb-run -a go test -count=1 -v -timeout=100s -run '^TestLiveGatewayClientConformance$' ./cmd/metiqd` | 0 each | `METIQ_CONFORMANCE_DAEMON` and `METIQ_GTK_SMOKE` point to the source-built binaries. GTK smoke passed, including prepend item identity and provisional and terminal stream receipts. |
| Windows ARM64 VM: `powershell -NoProfile -ExecutionPolicy Bypass -File apps/windows/build-sqlcipher.ps1 -Amalgamation sqlite3.c -MsysPrefix C:/msys64/clangarm64 -Architecture arm64` | 0 | Built the native DLL from the repository's pinned SQLCipher amalgamation. |
| Windows ARM64 VM: `dotnet test apps/windows/Metiq.Tests -c Release -p:Platform=ARM64 -p:MetiqSqlCipherArch=arm64 -p:RestoreSources=https://api.nuget.org/v3/index.json --disable-build-servers -m:1` | 0 | 84 passed, none skipped. |
| Windows ARM64 VM: `dotnet build apps/windows/Metiq.App -c Release -r win-arm64 -p:Platform=ARM64 -p:MetiqSqlCipherArch=arm64 -p:RestoreSources=https://api.nuget.org/v3/index.json --disable-build-servers -m:1` | 0 | Built the WinUI app; no interactive launch. |

The first post-rebase GTK full build exited 1 because W7.4 added the agent argument to `select_session` without updating `tests/smoke.h`; the GTK smoke now explicitly uses its `main` fixture agent. The initial Windows restore under isolated `DOTNET_CLI_HOME` exited 1 (`NU1100`, no source configured); the successful commands above supply the package source explicitly. No qualification status was promoted as a result of these checks.
