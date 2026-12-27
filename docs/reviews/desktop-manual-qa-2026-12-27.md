# Metiq desktop manual QA — 2026-12-27

## Round 3 — default first-run Chat on Linux

A fresh Wayland app profile paired with a fresh source-built daemon configured
from `defaultRuntimeConfigDoc`. The only fixture substitutions were the local
relay and streaming model wiring; the required-auth owner-only Nostr ACL was
unchanged. The app was relaunched with its saved device credential and rendered
both provisional and terminal Chat output without adding a `device_id` entry,
reloading the daemon, or re-pairing. Receipts: `/tmp/swarmstr-beads/qa/round3.NbulDM/`.

The live gateway checks the advertised method descriptor and records the concrete
scope admitted for that exact request before dispatch. Only an authenticated,
scope-enforced paired operator can use this proof instead of the legacy ACL for
ordinary control RPCs. Paired `chat.send` requires `operator.write`; relay and
shared-token authorization retain the legacy restriction. Sensitive paired
methods still need explicit authorization for the device fingerprint. Only a
structured sensitive ACL denial produces GTK's fingerprint-authorization hint.
The earlier round's manual ACL edit was part of diagnosis, not a first-run
requirement. `gui-proof.log` records pairing and Chat exits 0. The final Go
race suite exited 0 (`race-verified.log`), and the GTK controller and workspace
suites exited 0 (`vm-focused-final.log`). The VM scratch and disposable vault
were removed (`cleanup.log`).

## Round 2 — Linux VM, `f4ba5d8b` rebased onto `8a3ee2e0`

Receipts: `/tmp/swarmstr-beads/qa/round2.BW0gPP/`. The native GTK app ran on GNOME Wayland with a private D-Bus, AT-SPI bus, HOME/XDG and disposable Secret Service. The source-built daemon used a private bootstrap, loopback gateway and local scripted provider/relay. The foreground fixture supervisor relaunched the daemon at the same endpoint when config reload scheduled a restart. The macOS and Windows GUI lanes were not run in round 2.

**Root cause:** Device enrollment completed and granted `operator.read`, `operator.write`, `operator.approvals` and `operator.questions`. The independent daemon control ACL refused the paired subject's `sessions.list`, `chat.history` and background reads. Eight unauthorized requests closed the socket with `repeated unauthorized requests`; GTK rendered a generic authentication denial. This was not pending device approval or an ungranted write scope. The setup helper and manual setup both redeem a bounded pairing code; neither adds independent ACL entries. In the baseline VM, SIGHUP rejected the prior workaround because a SHA-256 Ed25519 device fingerprint is not necessarily a valid secp256k1 `control.admins[].pubkey`.

**Fix:** The daemon accepts an explicit `device_id` ACL selector with an explicit method list; it only matches on an authenticated paired operator WebSocket after scope admission. Nostr `pubkey` validation and grants remain separate. GTK explains the denial and points to **Gateway Device Key** and **Reconnect**. The documented first-run sequence now includes daemon-side authorization when the ACL requires it. Named, native profile buttons replace GTK 4.14's unnamed model-menu rows; a scrollable saved-profile section keeps the commands visible.

| Round 2 check | Result | Evidence |
|---|---|---|
| Fresh pair to working chat | PASS | `gui-supervised-pair.log`: named Add Daemon action, fresh loopback pairing, and display of the device fingerprint. `acl-supervised.log` and `fixture-supervised.log`: explicit method-scoped `device_id` grant and supervised restart at the same listener. `gui-final-chat.log`: newly paired profile connected without re-pairing; Send rendered provisional and terminal output (exit 0). |
| Chat ACL missing | PASS | `gui-fixed-denied.log`: observed the specific paired-devices authorization guidance before installing the ACL (exit 0). Baseline `gui-baseline.log` instead showed the generic denial (driver exit 2). |
| AT-SPI menu labels | PASS | `gui-fixed-pair.log`, `gui-supervised-pair.log`: GTK exposed **Add Daemon…** as a named actionable button. The workspace test asserts all five command labels. |
| Chat checklist | PARTIAL | Native provisional/final output, 200 turns, and mid-stream reconnect passed; empty replacement, tool activity, scoped Stop Reply, error rendering and session switching were not qualified. |
| Vault and permission | PASS for the tested denials | `gui-keyboard-vault.log` and `gui-keyboard-ydotoold.log`: locked the isolated Secret Service collection; GTK refused reconnect and displayed its unlock guidance (exit 0). `gui-revoke.log`: revoked the fixture device's operator token in daemon-owned config and reconnected; GTK rejected it and displayed the original fingerprint, not a replacement (exit 0). No separate interactive role-ceiling exercise. |
| Physical keyboard traversal | BLOCKED | User-local Noble `ydotool`, first in direct mode and then with a task-owned `ydotoold`, returned 0 for Alt+Tab; GTK never reported an active test window, so no Tab/Shift+Tab focus pass was claimed. AT-SPI action activation was verified separately. |
| Screenshots | BLOCKED | The user-local `gnome-screenshot` tool was available; the driver refused to capture a window that was not confirmed active. No image of another window or simulated capture was substituted. |

The focused GTK controller/workspace suites passed after review (`gtk-postreview.log`) and after preserving cache purge on the newly classified policy close (`container-final-focused-deps.log`, exit 0); the initial workspace fixture assertion lacked a listed profile and was corrected to exercise reconnect on a saved profile. The full Noble arm64 workflow reproduction after rebase passed (18 Meson suites, then source-built live GTK/gateway smoke; `container-rebased.log`, exit 0). Go build and race checks passed, including config parsing, namespace isolation, method denial and scope enforcement. The early post-review Go run exposed a missing test import; the corrected run is in `go-clean-final.log`. The VM scratch, fixture daemons, private keyring, input helper/socket and extracted packages were removed (`vm-cleanup.log`, exit 0). No macOS/Windows GUI, push, workflow dispatch, or Beads changes.

See [G6 manual checks](../clients/desktop-gates/G6.md#manual-checks) for the streaming stress and interruption matrix. The sections below retain the first round's historical results.

Initial source: `c24bf21d`; subsequently rebased onto `7fbf2da4` and `7e387f09` on local `feature/desktop-app`. Wayland interactions used the app builds at `c24bf21d` and `7fbf2da4`; the later rebase changed the workflow pin and Windows code, not the GTK workspace sources. See [G6](../clients/desktop-gates/G6.md) for its separate manual matrix. A partial observation is not a checklist pass. Native tests, headless fixture output, hosted CI and interactive desktop evidence are reported separately.

Evidence root on the Mac: `/tmp/swarmstr-beads/qa/run.HMzuKf/`. Logs referenced below are relative to that root. The macOS test host was Darwin arm64, macOS 27.0.1 (26A434), Xcode 27.0 (27A266a). The Linux VM was Ubuntu 24.04 arm64, GNOME 46/Wayland, GTK 4.14.5 and libadwaita 1.5.0; no theme override and no high-contrast qualification. The GTK GUI used isolated HOME/XDG, a private session/accessibility bus and namespaced GNOME Keyring instance, with a source-built daemon, fixture relay and fixture streaming provider on loopback. No real profiles, daemons, signers or vaults were used.

## macOS — `swarmstr-4b9z`

`mac-access.log`: System Events timed out (`-1712`, exit 1); a direct `AXIsProcessTrusted()` probe returned `false`. A disposable GUI login with Accessibility authorization was not available. The developer bundle was not launched as the operator to work around these constraints; signed Data Protection Keychain custody, real signer devices and VoiceOver are independently unqualified. A separate in-memory-vault smoke paired, reconnected by device token and streamed provisional/final chat against a dedicated daemon (`mac-smoke.log`, `mac-smoke-rebased.log`, `mac-smoke-final.log`; exit 0 each). It did not open an AppKit window or the login Keychain.

| Checklist | Result | Gap |
|---|---|---|
| 1. Trust | BLOCKED | No GUI/Launch Services setup, cancel, invalid endpoint, Diagnostics, profile inspection or restart. |
| 2. Fail closed | BLOCKED | No GUI bootstrap, setup code, token revocation or error-state check. |
| 3. Isolation | BLOCKED | No paired profile/session switching exercise. |
| 4. Conversation | BLOCKED | Headless stream passed; native shortcuts, interim/tool/final UI, empty delta, abort and disconnect were not exercised. |
| 5. Approvals and questions | BLOCKED | No pending/stale/expired/secret-answer GUI exercise. |
| 6. Background and Quit | BLOCKED | No window/menu lifecycle or pending-run Quit exercise. |
| 7. Accessibility and appearance | BLOCKED | No VoiceOver, Full Keyboard Access, light/dark, focus, Settings shortcut or menu-bar reopen. |
| 8. Device custody and trust | BLOCKED | No entitled signed app/access group or second architecture. |
| 9. Rotate, delete and re-pair | BLOCKED | No production vault lifecycle or revocation receipt. |
| 10. Real signer interoperability | BLOCKED | No disposable external signer/QR device or GUI challenge. |
| 11. Signer reconnect and removal | BLOCKED | No real signer restart, rotation, removal or signer-side revocation. |

Scope-text drift, from source only: the default build still does not open relay-chat profiles, but `METIQ_EXPERIMENTAL_RELAY_CHAT=1` builds a separate experimental window (`build-app.sh` and `MetiqApp.swift`). The blanket statement about missing notification actions is stale: `OSIntegration.swift` registers a native `open-route` category action. This is not delivery or interaction evidence.

## Linux GUI — `swarmstr-guvx`

| Scenario | Result | Evidence / remaining gap |
|---|---|---|
| First run | PARTIAL | `linux-ui-onboarding.log`: AT-SPI selected the first Add Daemon menu item, clicked **Connect to a Daemon**, exposed the daemon address and bootstrap fields, and clicked **Cancel**. Returned to the unpaired workspace with no profile JSON (exit 0). Did not independently count vault items or gateway requests. |
| Local trust | PASS | `linux-ui-pair.log`: entered the exact private bootstrap file and loopback address, clicked **Trust and Pair**, observed **Connected** and a saved profile. `linux-ui-reconnect.log`: relaunched against the same daemon with the bootstrap path moved away and observed **Connected** (both driver exits 0). The pre-rebase daemon was retained for the credential restart across the rebuild. |
| Invalid local trust | PARTIAL | `linux-ui-symlink.log`: a symlink to the valid bootstrap was rejected with **Could Not Pair Daemon** / **Cannot read a shared token from the selected private bootstrap file**; profile count remained one (exit 0). Other invalid inputs not exercised. |
| Vault and permission | NOT RUN | No lock, unlock denial, revoked device or restricted ACL exercise. |
| Profiles | NOT RUN | No two-daemon/late-reply exercise. |
| Chat | BLOCKED | In `linux-ui-chat.log` and `linux-ui-chat-admitted.log`, the app exposed **Message**, accepted fixture text and invoked Send, but displayed **The daemon did not grant access** (driver exit 2 both times). Adding a method-scoped ACL entry for the displayed fingerprint and signaling the isolated daemon did not clear it. The specific rejection was not isolated to reload, admission or scope; no active-stream claim or product defect assigned. |
| Reconnect | NOT RUN | Credential restart is not a socket drop during a turn. |
| Pending decisions | NOT RUN | No second-client, expiry or restart exercise. |
| Status | PARTIAL | Connected Overview exposed daemon-reported support for approvals/questions and explicit unavailable states. Did not drop the daemon and check the Status projection for stale fields. |
| Background | NOT RUN | Private bus did not qualify the login portal or window-hide delivery. |
| Quit | NOT RUN | No Ctrl+Q during a daemon-owned run. Fixture termination is cleanup, not this test. |
| Version skew | NOT RUN | No separate older daemon. |
| Local signer | NOT RUN | No disposable Grotto session. |
| Remote signer | NOT RUN | No interactive bunker/QR fixture exercise. |
| Switching and cancellation | NOT RUN | No pending signer request across switch or Quit. |
| Device Nostr key | NOT RUN | No Nostr key reuse/rotation/locked-vault receipt. |
| Gateway device | PARTIAL | `linux-ui-device.log` exposed the selected device’s public fingerprint (exit 0). No independent daemon-side fingerprint comparison, rotation, deletion or revocation. |
| Identity HIG | NOT RUN | No narrow/Orca/high-contrast pass of signer/device dialogs. |

The old bead text describing no node runtime is not a current native surface inventory. Capture, signer and relay-chat code presence is not a claim of interactive support. The pinned relay-chat build option supplies signer/relay adapter code and does not by itself enable a GTK relay-chat workspace.

### GNOME HIG

Reviewed the local GNOME HIG skill references and compared the live AT-SPI tree with `apps/linux/data/window.ui` and `apps/linux/src/app/workspace.c`. Orca was installed on the VM, but spoken announcements were not observed from the isolated session.

| Check | Result | Observation |
|---|---|---|
| [Sidebar](https://developer.gnome.org/hig/patterns/nav/sidebars.html) and [adaptive layout](https://developer.gnome.org/hig/guidelines/adaptive.html) | PARTIAL | Named **Workspace Sections** and named rows exposed. No 1024×600 or 360×294 measurements or long-string overflow checks. |
| [Header bars](https://developer.gnome.org/hig/patterns/containers/header-bars.html) | PARTIAL | **Daemon Profiles** and **Main Menu** exposed named toggles; both have source tooltips. Drag area and narrow grouping unverified. |
| [Keyboard](https://developer.gnome.org/hig/guidelines/keyboard.html) | NOT RUN | AT-SPI activation does not certify physical keyboard traversal, accelerators or no implicit confirmation on Return. |
| [Accessibility](https://developer.gnome.org/hig/guidelines/accessibility.html#accessible-names) | FAIL (menu names only) | On GTK 4.14.5, the opened Daemon Profiles popover exposed five actionable `menu item` nodes with empty names (`linux-ui-actions.log`); selecting by position opened onboarding. The app supplies nonempty `GMenu` labels in `profile_menu()`; the exact cause of the missing names was not isolated. No claim about Orca, 200% text, contrast, or color-only state. |
| [Writing style](https://developer.gnome.org/hig/guidelines/writing-style.html) | PARTIAL | **Trust This Daemon?**, **Cancel** and **Trust and Pair** were exposed; the explanatory sentence distinguishes a private bootstrap file from an authorized operator's setup code. No full server-markup/adversarial-text pass. |
| [Dialogs](https://developer.gnome.org/hig/patterns/feedback/dialogs.html) | PARTIAL | Trust/cancel were explicit and separate; Cancel left no profile. Narrow fit, focus order and approval confirmation not verified. |

No screenshot was accepted: the GTK capture driver observed that its window was not active and did not capture another window; macOS did not have a qualified app window. No synthetic screenshots were substituted.

## Windows ARM64 — swarmstr-vdwm9

Windows 11 Pro build 26300 (ARM64), unpackaged WinUI Release app at `37fb06e0`. Windows sources were unchanged at the final `15f0946c` rebase; daemon tests were rerun there. Windows SSH was used to build and schedule the one-shot tasks, not as a desktop. The native app ran under disposable standard users in RDP sessions from Ubuntu 24.04 ARM64 (`xfreerdp` with a private Xvfb and temporary client configuration). Session 4 supplies the route and pairing observations. The source-built `w76` fixture used synthetic credentials, a loopback relay and provider, and a localhost WSS reverse forward. The matching CA was consented to in the disposable user's root store, not in the operator's store or machine root store.

| Bead | Result | Evidence and limit |
|---|---|---|
| `swarmstr-vdwm9` | PARTIAL; trusted pairing not confirmed | UIA selected all ten shell routes. Narrator started, and the system contrast flag was toggled and restored. The keyboard-input probe observed OS focus rather than app focus. Pairing returned **Pairing was not confirmed**; there was no **Connected** receipt. See [Windows workspace acceptance](../../apps/windows/WORKSPACE-REVIEW.md#interactive-acceptance). |
| `swarmstr-benuf` (G6) | BLOCKED / NOT RUN | Native Chat and Library navigation were observed without a connection. No 200-turn, stale-steering, native save cancellation or held-stream reconnect run qualified. See [G6](../clients/desktop-gates/G6.md#windows-11-arm64-vm--2026-12-27). |
| `swarmstr-750u9` (G7) | BLOCKED / NOT RUN | Disconnected UIA page trees are not live management reads or mutations. No typed save/conflict, scope denial, stale approval, Edge OAuth cancellation or provider/channel flow qualified. See [G7](../clients/desktop-gates/G7.md#windows-arm64-vm--2026-12-27). |

Initial RDP setup failed when Task Scheduler could not resolve the relative account name. Using the machine-qualified disposable account resolved authorization for the task; a separate attempt then reached Windows' disconnect-only handoff prompt and timed out (FreeRDP exit 12). Confirming that prompt via keyboard let the standard user log on. The pairing failure occurred after the app launched; TLS, actual credential entry, and gateway admission were not independently isolated. A later driver also encountered an exact UIA-name mismatch while looking for **Add Daemon.** No product regression was isolated or fixed. No Metiq screenshot met the foreground criterion; the RDP and certificate-dialog diagnostic captures are not app evidence.

| Check | Exit / result |
|---|---|
| ARM64 pinned SQLCipher build, `dotnet test`, ARM64 unpackaged `Metiq.App` build | `0 / 0 / 0` on the initial snapshot (277 tests) and rebased Windows source (278 tests); no skips. Build-server shutdown exited `0`. |
| `go build ./...`; `go test -race ./cmd/metiqd` after final rebase | `0 / 0` at `15f0946c` (`go-latest.log`). |
| `go test ./...` | `1` at `37fb06e0`: `TestAdvertisedMethodsDispatchWithScopes` hit a context deadline at `gateway_catalog_dispatch_test.go:160`. The broad run was not repeated on `15f0946c`. |
| Source-built WSS fixture lifecycle | `0` on the RDP attempts that reached the final fixture; startup and shutdown only, not Windows WSS admission. |
| Interactive driver | No qualified completion: the first standard-user attempt did not signal completion; the follow-up was explicitly stopped (`125` abort marker). |
| `bd show --json` for all three beads | `1`: missing local Dolt database; used the tracked JSONL. No Beads writes. |

Windows receipts are under `/tmp/swarmstr-beads/winqa/` (`rebased.f7XKD1/session4-ui.log`, `paired.tree`, `route-*.tree`, `build.log`, `go*.log`). The first RDP controller failed to move an active transcript during cleanup. A follow-up overlapped that session despite use of the shared `lockf` path; the follow-up was stopped. Independent cleanup verified that all QA tasks, disposable users and certificate-bearing profiles, firewall rules and Windows build/staging directories were absent, the original console session was active, and RDP was disabled with TermService stopped (`cleanup-verified.log`, exit `0`). The Linux RDP scratch was absent (`linux-cleanup.log`, exit `0`); the loopback daemons and tunnels were stopped and local builds and transient keys removed. The W8.5 signed MSIX run, x64 runtime, macOS UI, and Native GTK qualification were outside this Windows QA run.

### Windows follow-up: loopback setup and management grants

The first follow-up RDP span opened **Set Up Metiq** but hit a UIA driver error before setup. The second standard-user span opened **Set Up This Computer** and completed identity generation; **Prepare Configuration** stayed on Configuration and did not reach the provider check. The driver had omitted the synthetic provider key. A private Go wizard IPC fixture reproduced the rejection (`phase=configuration`, `code=request-failed`) with a blank key, then completed setup with the populated fixture (exit `0`). That is a harness diagnosis, not evidence of Windows pairing or daemon startup.

Windows previously asked for a fixed scope list both at redemption and on reconnect. The pairing dialog now has an unchecked administrator opt-in, and reconnect uses the scopes approved by the daemon for the paired token. The daemon still independently enforces sensitive `device_id` ACLs. Settings distinguishes the daemon's structured `CONTROL_ADMIN_ACL_REQUIRED` rejection from missing scope and shows the paired fingerprint when available. No daemon authorization rule was changed.

| Follow-up check | Result |
|---|---|
| Local **Set Up This Computer** | **BLOCKED** before provider verification in the interactive attempt. The corrected synthetic-credential attempt did not start: the W8.5 process still held the shared Windows lock after more than 26 minutes, and this run cancelled its own waiter without touching the holder. |
| Local **Connect to a Daemon** / trusted WSS | **NOT RUN** in this follow-up. No additional Schannel, CA, hostname or setup-code verdict; the earlier unconfirmed WSS pairing remains unisolated. |
| G6, G7, keyboard, Narrator speech and contrast legibility | **NOT RUN** in this follow-up. No live stack or qualifying app captures. |
| ARM64 app and focused tests during implementation | Debug app build `0`; focused Windows tests `0` (6 passed) before the API-compatibility, frame-fragment and Settings-hint follow-ups. The first full Windows suite under SSH exited `1` (258 passed, 20 failed: 19 DPAPI access denials and one dependent sender cryptographic failure); no interactive full-suite result. |
| Final pairing and Settings denial tests | Portable .NET 9 ARM64 on macOS, `0` (3 passed) after rebase to `1bc893fe`. This exercises WebSocket request scopes and diagnostic classification, not WinUI, DPAPI, or Schannel. |
| Go gates | `go build ./...` and `go test -race ./cmd/metiqd`: `0 / 0`. `go test -count=5 -run '^TestAdvertisedMethodsDispatchWithScopes$' ./cmd/metiqd`: `0` on both bases; no reproduced deadline failure and no Go fix. |

Receipts: `/tmp/swarmstr-beads/winqa/live.fIo20d/`. Both follow-up RDP attempts removed their disposable accounts, user profiles and scheduled tasks, restored the original console, and restored the disabled/stopped RDP baseline. A separate cleanup check verified the task's Windows build directory, users, profiles, firewall rules and tasks were absent. Task-owned Linux RDP scratch, local build artifacts and fixture keys were removed. The Windows VM lock was not bypassed for a subsequent interactive span. G5, G6 and G7 remained open in that pass.

### Windows follow-up: live connection, transport, and manual gates

Windows 11 ARM64; fresh, disposable standard-user RDP profiles, an unpackaged Debug WinUI build with the documented development helper opt-in, and a source-built daemon on the Windows VM at `127.0.0.1`. Only relay/model wiring and synthetic credentials were changed for the first-run test; subsequent fixture ACLs were separate. The Windows and daemon sources were based on `eaeaf6b4`, including stop-pipe readiness fix `4b7f1a2a`. This is not signed-package or x64 qualification.

**Root cause of the default workspace denial.** First-run setup created a service and a paired profile, but the Windows context asked for `memory.changed` in the same request as Chat. The default paired device could subscribe to Chat, but had no grant for private-memory events. `wizard-wire.log` records the real gateway’s `INVALID_REQUEST: memory subscription not allowed` for the mixed request and its acceptance of Chat separately. Windows now requests the optional event separately and tolerates only the gateway's two known private-memory denials, and only if ordinary events were already admitted. No gateway authorization, profile trust, or subscription timing was relaxed. The fixed native app reached **Connected** after **Set Up This Computer**, including provider verification, trust, and service startup, without a `device_id` ACL edit (`span-memory-green/ui.log`).

**Trusted WSS.** A fresh explicit **Connect to a Daemon** flow wrote a second profile for plain WS and a third for WSS, and each selected profile reached **Connected**. The test user consented to the exact CA in `CurrentUser\Root`. The WSS leaf included the loopback IP as a SAN, and the fixture recorded two TLS 1.3 WebSocket upgrades: pairing and the paired reconnect (`tls.log`). The app uses the system's chain/name decision and has no separate WSS pin. This rules out an inherent SChannel/ARM64, per-user store, or SAN incompatibility in the verified setup. Earlier UIA attempts either mis-invoked the fixture or accepted the prior **Connected** badge before the new pairing had settled. The original historical WSS failure did not capture a TLS or gateway error, so its underlying rejection cannot be assigned to a particular layer.

**DPAPI.** The previous 20 crypto-dependent failures did not recur. CurrentUser protect/unprotect succeeded both in Windows SSH with the user's hive loaded and in a disposable standard-user RDP session. The original ARM64 build passed all 281 tests in both contexts. This establishes that SSH is not inherently incompatible with DPAPI; the earlier effective profile/key state was not recorded, so the precise cause of that historical run remains unknown. No DPAPI product change was made.

**Go deadline.** `go build ./...`, `go test -race ./cmd/metiqd ./internal/daemonservice ./internal/memory/...`, and `go test -count=5 -run '^TestAdvertisedMethodsDispatchWithScopes$' ./cmd/metiqd` all exited `0` (`go-checks.log`). The earlier catalog deadline did not reproduce; no timeout or retry was added.

| Evidence | Result |
|---|---|
| Windows source regression and build | Red: the three original subscription regressions failed on the baseline. Green: all 285 Windows ARM64 tests passed (zero skips) after review, including direct rejection of the ordinary subscription. Debug WinUI app build and build-server shutdown both exited `0` (`red-test.log`, `review-green-test.log`). |
| Local setup and explicit pairing | **PASS** for the default wizard, a distinct manually paired plain WS profile, and a distinct WSS profile. [Connected over WSS](assets/manual-qa-2026-12-27/win-live-wss.png). |
| G6 long conversation, steering and save cancellation | **PASS** for 200 consecutive WinUI turns, stale-run rejection with the draft retained, and Cancel in the native Save As picker. The existing sentinel was unchanged and no partial file was present. Deliberate scroll anchoring, positive steering and the active transfer Cancel button were not qualified. [Long session](assets/manual-qa-2026-12-27/win-long-chat.png). |
| G6 held-stream reconnect | **BLOCKED after interruption**: provider cancellation was observed when the daemon stopped. The test proxy left the client side open on upstream EOF; there was no subsequent WSS upgrade or provider receipt for turn 201. The isolated proxy regression reproduced that defect (exit `1`) and passed after closing the client on upstream EOF (`0`). Not rerun in WinUI with the corrected proxy. |
| G7 settings, authorization and provider | **PARTIAL**: saved a typed field and read `0.41` back from the daemon. The non-admin view was read-only; the admin view without the device ACL showed the authorization hint. The daemon rejected the fixture's stale `baseHash` after a competing write. The provider confirmed 200 streamed requests. Stale approvals were blocked by Windows executable binding. Edge reached the local mock consent endpoint, but cancellation and channel traffic did not qualify. See the [per-page checks](../clients/desktop-gates/G7.md#windows-arm64-vm--2026-12-27). |
| Narrator | **PARTIAL**: Narrator’s own Speech Recap named the Metiq window and “Add Daemon., app bar button, 1 of 2” (`narrator-focused.log`). A separate recap also named the Metiq **More options** button. This is speech for app controls, not a pass for graph or live-region announcements. |
| Narrow focus and high contrast | **PARTIAL / PASS for sampled view**: five system Tab/Shift+Tab events stayed on-screen in Metiq at 650×680; one stop was unnamed. The [foreground contrast screenshot](assets/manual-qa-2026-12-27/win-high-contrast.png) shows legible Library labels, artifact details and focus outlines. The contrast flag was restored. |
| G10 graph | **FAIL for latency; partial keyboard**: independent readback of 5,000 records after 100 successful link writes, then live WinUI open **5.45 s** and two-node filter **6.09 s** (dispatch to UIA). Node, relation, scope and tag focus worked; graph speech and cross-device key copy did not qualify. See [G10](../clients/desktop-gates/G10.md#windows-arm64-vm-manual-checks--2026-12-27). |

Receipts are under `/tmp/swarmstr-beads/winqa/solo.f6GyP5/`. The run held the Windows lock across each separate interactive span. Per-span receipts and `cleanup-verified-current.log` confirm the disposable accounts, tasks, profiles (including the test CA), scoped RDP firewall rules, Windows build and Linux RDP scratch were removed. RDP is disabled and TermService is stopped; the operator's session was left signed in and disconnected. `go test ./...` passed on the final Go sources, and the post-rebase build, catalog five-run check and `git diff --check` exited `0` (`go-all-current.log`, `rebased-final-checks.log`). No push, merge, hosted workflow or Beads command was run in this follow-up.

### Windows ARM64 graph and approval requalification

The baseline Windows daemon logged the full `6457ba339d5fef8d2c239e22efdec02d4cefd6c7` revision; `2f390fef` is an ancestor. All tests used disposable standard-user RDP sessions and a local relay, model stub, and TLS fixture. The development WinUI app was unpackaged; these are not MSIX or x64 results.

| Check | Result | Evidence |
|---|---|---|
| 5,000-record WinUI graph | **FAIL for the 500 ms target** | The revised app's open/filter measurements were **5,218 / 4,120 ms** to UIA. The paired requests took **3,285 / 2,001 ms** in the WSS proxy, while the direct Windows SQLite benchmark had p95 **87–108 / 51–52 ms**. The database benchmark does not qualify the live query path. WinUI now publishes virtualized lists and one combined edge path from an off-thread render snapshot. See [G10](../clients/desktop-gates/G10.md#windows-arm64-requalification-separate-sqlite-gateway-and-winui-costs) for definitions. |
| Daemon executable binding and stale approval | **PASS** | The Windows binding test failed before the change on an absolute `.exe` without POSIX execute bits, then passed. The Windows path must name a canonical native executable explicitly; the binding still verifies file identity, arguments, CWD, and effective environment. A live fixture request appeared in Overview. Another client denied it, a stale decision was refused, and the native row disappeared. |
| Edge OAuth cancel | **PASS** | The mock HTTPS consent endpoint recorded Edge. Windows **Cancel Authorization** removed the pending flow; an independent read reported `requires-authorization` and `cancelled`, with no credential. |
| WSS held-stream reconnect | **PASS** | The provider positively observed the original held request and its disconnect. After the restarted daemon reconnected, a new native send got reply 201; the stub did not receive a replay of the original request. The corrected fixture proxy closes its client on upstream EOF, and WinUI retries only temporary gateway HTTP status failures. |

| Provider and local Nostr channel | **PASS for the local fixture** | A disposable NIP-17 peer received relay OK, sent a sealed message over the local relay, and verified and decrypted the daemon's reply containing the model stub's output. No external provider or relay was used. |
| Focusable UIA names | **PASS for mounted routes** | The window audit covered all ten top-level routes after observing each route's visible content marker. No visible, enabled, keyboard-focusable ControlView element lacked a UIA Name. This does not identify the one historical unnamed stop by itself or cover unopened dialogs. |
| Graph keyboard and Narrator | **PARTIAL / NOT QUALIFIED** | Native scope, tag, node and relation focus were observed. Link type did not get verified foreground focus, and no graph-specific Narrator speech was captured. |
| Native key copy | **BLOCKED** | The GTK path was not run. The two-Windows-profile fallback reached independent daemon connections on a common local relay, but the second profile's native Memory sync tab was unavailable; completion was not observed. |

Native Windows ARM64 tests and the WinUI Debug build exited `0` (294 tests, no skips), including the 5,000-record view-model performance regression, the proxy-handshake classification tests, and pairing visibility before replication status. Host Go build, focused race tests, five runs of `TestAdvertisedMethodsDispatchWithScopes`, and the full Go suite all exited `0`.

Raw timing and live task receipts are in `/tmp/swarmstr-beads/winqa/refine.SuTUcq/`. `cleanup-verified.log` confirms that the disposable Windows and Linux RDP resources and remote build directory were removed, Windows RDP was restored to stopped/denied, and the original console remained disconnected, not logged off.

### Windows ARM64 live graph follow-up

The graph RPC delay reproduced on both direct WS and trusted WSS on the VM. The end-to-end trace isolated it to repeated filesystem workspace-identity resolution inside the record admission callback: 8,001 lookups on open and 5,006 on the two-node filter. The fixed daemon performs two lookups, one on admission and the other before the final live graph/forget proof. The initial and continuation regression failed with the unsafe lookup ordering and passed for SQLite and JSON+FTS with the corrected ordering. There was no change to which clients or records may be admitted.

| 5,000-record fixture | Open, median / worst | Filter, median / worst |
|---|---:|---:|
| Final direct WS RPC | **207 / 234 ms** | **90 / 108 ms** |
| Final trusted WSS RPC | **116 / 119 ms** | **79 / 90 ms** |

All 32 fixed loopback RPC samples met the <300 ms target. The baseline/fixed stage timings, response sizes and standalone keyed/unkeyed ARM64 SQLCipher control are in [G10](../clients/desktop-gates/G10.md#windows-arm64-live-graph-hot-path-follow-up). Receipts: `/tmp/swarmstr-beads/winqa/graph-live.Bk68MvNr/`.

Native Windows-to-Windows key copy completed over a single isolated NIP-42 loopback relay. The target's initial Hello omitted pairing while it had no resident. With the same sole test resident bound on both independent daemons, the target advertised the ceremony, the two WinUI profiles showed matching comparison values and completion, and the target saved its enabled protected-key reference (`native-run-4/`).

The first-frame probe found that opening Graph while recent Records loaded added **11.8 s** of queueing. The Recent handler now verifies workspace identity at the same bounded read boundaries and rechecks retained heads afterward. The final WinUI sample queued **0.8–2.2 ms**. The first frames rendered in **562/614 ms open** and **929/479 ms filter** (two samples each); both new timing targets were **not consistently met in the RDP session**. The daemon recorded **398–610 ms** per RPC there, of which **361–572 ms** was storage wall time. The separate direct-client loopback matrix was under 300 ms. No RDP-vs-headless storage cause was proven.

Native keyboard focus landed on the Link type ComboBox, node and relation. Narrator's own Speech Recap named the graph inspector and **Link type, Any, combo box, collapsed**. It did not independently capture speech for the node or relation.

Windows ARM64 Release suite and WinUI Debug build passed (295 tests, no skips). Host Go build, full non-race suite and five scope-catalog runs exited `0`. The full daemon and gateway WS race packages passed; the combined broad race run hit the four-minute test deadline while running `internal/memory`. The named test passed alone under `-race`, as did the focused memory and final graph/recent daemon race runs. `native-run-6/` contains the final WinUI frame, client decode and Narrator receipts. `cleanup-verified.log` confirms the disposable accounts, profiles, tasks, temporary root trust, remote build and Linux RDP scratch were removed; RDP was restored to stopped/denied and the original console was left disconnected, not logged off.

## Checks and findings

| Check | Result |
|---|---|
| `go build ./...`; `go test -race ./cmd/metiqd` | 0; 0 before and after rebases (`go.log`, `go-rebased.log`, `go-final.log`). The final uncached `-count=1` race run also exited 0 (`go-final-uncached.log`). |
| `bash apps/macos/build-app.sh` | 0 before and after rebases (`mac-build.log`, `mac-rebased.log`, `mac-final.log`), including native wake-spotter CTest. |
| Swift native suite | 0 under an isolated home with trusted ancestry: 105 Swift Testing cases and 13 XCTest cases (`mac-test-clean-private-home.log`, `mac-rebased.log`, `mac-final.log`). Earlier environment attempts exited 1: helper tests correctly rejected executables below the world-writable temporary directory, and reusing one Swift scratch via both `/tmp` and `/private/tmp` hit duplicate compiler-module identities. No trust checks changed. |
| Ubuntu VM Meson setup and compile | 0 (`linux-vm-build.log`); post-rebase compile 0 (`linux-vm-rebased-build.log`). |
| VM Meson test, private D-Bus/Xvfb | 2: 10 passed, WebKit sandbox rejected loopback setup (`bwrap: RTM_NEWADDR: Operation not permitted`), and SQLCipher failed in fixture cleanup after 17 passing assertions (`linux-vm-test.log`). No VM policy change or system package install. |
| VM focused SQLCipher desktop store with fixture fix | 0 (`linux-vm-store-fixed.log`). The private runtime directory had a GVfs mount racing the shell EXIT trap. `GIO_USE_VFS=local` in the local-file-only signer/store harness prevents that mount; no product behavior or assertions were changed. |
| Local Noble arm64 container | 0 before and after the last rebase (`linux-container-complete.log`, `linux-container-final.log`): disposable Ubuntu 24.04.5 derivative `swarmstr-terminal-ci:terminal-verify.GrXtKO`, `--privileged`, source mounted read-only and copied, workflow apt list, DSP build, exact pinned nostrc fetch/build, full Meson build, 18/18 suites in both runs, live isolated daemon/GTK smoke. The final run used nostrc `00f57699da3ae067924b71dc1e54d30b29580eba`. The WebKit sandbox remained enabled; the workflow's user-namespace/AppArmor step was retained. First vanilla Ubuntu run omitted the single-line pinned fetch while extracting the workflow and exited 1 before nostrc configure (`linux-container.log`); that was a QA script error, not a product failure. |
| Hosted GTK | At the last snapshot for [`7e387f09`](https://github.com/chebizarro/swarmstr/actions/runs/52102195575), x86_64 passed and arm64 was in progress. [Native GTK desktop, `7fbf2da4`](https://github.com/chebizarro/swarmstr/actions/runs/52101226963): x86_64 passed; arm64 failed in `relay chat wire and Go interoperability`, 17/18 suites. `TestRemoteChatNativeLoopback` expected a normal WebSocket close, got `use of closed network connection`, and the HTTP fixture reported after subtest exit (`hosted-linux-arm-failure.log`). The failure did not reproduce in the local Noble arm64 run. [Previous run, `c24bf21d`](https://github.com/chebizarro/swarmstr/actions/runs/52100213177): both jobs passed. |
| Hosted macOS | `macos-native` is a job in Client conformance. The [job at `7e387f09`](https://github.com/chebizarro/swarmstr/actions/runs/52102195578/job/161105518022) was queued; [the earlier job at `c24bf21d`](https://github.com/chebizarro/swarmstr/actions/runs/52100213247/job/161099142497) passed. |

Both fixture daemon supervisors shut down cleanly (exit 0). The disposable containers used `--rm`; the Mac build/home/fixture directories and the VM scratch (including the failed test's stale GVfs directory) were removed. No system service was installed and text receipts were retained.

Neither workflow exposes `workflow_dispatch`; no runs were triggered. Beads were read via `.beads/issues.jsonl` after `bd show --json` returned missing Dolt database (exit 1). No Beads writes, push or merge. The Windows VM work is recorded separately above.
