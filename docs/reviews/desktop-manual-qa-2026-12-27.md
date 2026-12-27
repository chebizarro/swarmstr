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

Receipts: `/tmp/swarmstr-beads/winqa/live.fIo20d/`. Both follow-up RDP attempts removed their disposable accounts, user profiles and scheduled tasks, restored the original console, and restored the disabled/stopped RDP baseline. A separate cleanup check verified the task's Windows build directory, users, profiles, firewall rules and tasks were absent. Task-owned Linux RDP scratch, local build artifacts and fixture keys were removed. The Windows VM lock was not bypassed for a subsequent interactive span. G5, G6 and G7 remain open.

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
