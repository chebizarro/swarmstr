# W5.3 Windows workspace: DD8 component evaluation

Issue: `swarmstr-5v4ua.24`. This is the record for the issue owner to attach; no Beads writes were made.

| Need | Choice | Fit |
| --- | --- | --- |
| Native routed window and narrow navigation | WinUI 3 `Window` and `NavigationView` | Adaptive pane visibility and built-in collapse, named routes and a single logical content tree. Native focus order, access through UI Automation, and system themes. |
| Daemon/session choice, history and status | `ComboBox`, `ListView`, `TextBlock`, `CommandBar` | Native selection and text semantics; explicit accessible labels and text for states, no color-only signals. The surface renders safe text, never HTML. |
| Pairing and failure | `ContentDialog`, `TextBox`, `PasswordBox` | Modal focus and dismissal semantics, no echoed setup code, clear consent for the exact address and selected trust transport. |
| Background and restore | `AppWindow` closing event and `OverlappedPresenter` minimize | The taskbar remains a normal way to restore the app; closing the presentation does not tear down the gateway. Explicit Quit is separate. |

The chosen controls are in the pinned Windows App SDK. This stops at DD8 steps 1 and 3: native controls and compositions, not new reusable widgets. No third-party control, weak dependency, extraction, embedded browser, bridge or manifest exception is needed. Shell settings and workflow pages not delivered by W5.3 are visibly unavailable; this record does not choose components for future surfaces.

## Interactive acceptance

Use a signed internal package and a disposable Windows desktop account on Windows 11 24H2. Record OS, architecture, package and observations under `swarmstr-5v4ua.24`:

- Install and activate the package. Verify packaged startup, load of the selected profile, DPAPI across quit/relaunch, and no unintended second writer.
- With Narrator, navigate all nine sections, the daemon and session selectors, and history. Check action names, selection, connection state announcements and dismiss/return focus in pairing and failure dialogs.
- Repeat with a system contrast theme and at narrow widths. Check pane dismissal and rediscovery, keyboard focus visibility, meaningful text without color, and that actions remain reachable in the command overflow.
- Open windows on two profiles, include a valid system-trusted WSS endpoint, and verify active subscriptions through close/minimize, taskbar restore, profile switching and explicit Quit. Confirm the daemon stays alive and pending approvals are not modified. The automated WSS test verifies refusal of untrusted TLS; it does not qualify acceptance of a deployed certificate chain.

The headless lifecycle tests exercise the workspace model, not WinUI rendering or Narrator. ARM64 package construction and interactive installation are separate checks. Hosted CI and x64 runtime results must be recorded separately from the ARM64 VM.

### Windows 11 ARM64 VM — 2026-12-27 (`swarmstr-vdwm9`)

Windows 11 Pro build 26300, disposable standard-user RDP session from the Linux VM, unpackaged Release app from `37fb06e0` (unchanged Windows sources at `740fd0b7`). See the [manual QA report](../../docs/reviews/desktop-manual-qa-2026-12-27.md#windows-arm64--swarmstr-vdwm9) for receipts, exits and cleanup. **G5 is not qualified.**

| Check | Result | Observation |
|---|---|---|
| Native routes and UIA labels | PASS for disconnected navigation only | UI Automation selected Overview, Chat, Tasks, Routines, Library, Capabilities, Connections, Settings, Diagnostics and Workspace. The shell exposed **Daemon profile** with help text **Select daemon**, and **No active daemon**. Connected session/history controls and pairing-dialog return focus are unverified. |
| Narrator | PARTIAL | Started Narrator in the disposable session; route names and profile help text were inspected through UIA. No spoken announcements were captured; the managed UIA probe did not establish `LiveSetting` behavior. |
| High contrast | PARTIAL | Turned on the OS contrast flag (`126 → 127`) and restored it (`126`). No confirmed foreground capture, so page legibility, focus indicators and overflow remain unqualified. |
| Narrow keyboard focus | BLOCKED | The window resize was accepted, but Tab/Shift+Tab focus readings belonged to the OS **Lock** control, not Metiq. UIA route selection is not evidence of keyboard traversal. |
| Trusted interactive WSS | FAIL for this attempt | The exact disposable CA was installed in the test user's root store. After **Pair**, Metiq displayed **Pairing was not confirmed** rather than **Connected**. The run did not distinguish TLS, credential entry and pairing admission; no product root cause is assigned. Multi-profile and minimize/restore/Quit subscription checks were not run. |
| Signed MSIX / x64 | NOT RUN | MSIX installation belongs to W8.5. No x64 execution in this ARM64 run. |

## W7.2 Connections (swarmstr-5v4ua.39)

WinUI headings, text boxes, buttons, an Image and a ContentDialog use native
focus, high-contrast styling and automation. The destructive dialog defaults
to Cancel. WinUI has no general QR encoder; use the MIT-licensed
[QRCoder 1.7.0](https://github.com/Shane32/QRCoder/releases/tag/v1.7.0)
(October 2025), whose PngByteQRCode renderer emits PNG bytes without invoking its transitive
System.Drawing dependency or a native QR DLL. The native Image supplies the automation name; a pairing code
is the accessible text alternative. ZXing.Net would also encode but brings
scanning features this page does not need; hand rendering, extraction and an
isolated web view add code or an engine without improving the result. Node
removal is the only node credential revocation RPC; device tokens support
rotate and revoke separately. No interactive Narrator or scan test was run.

## W7.6 management surfaces — swarmstr-5v4ua.43

DD8 step 1: WinUI text blocks, buttons, stacked sections and a ContentDialog
cover the four pages without another renderer. The confirmation names the
selected job, explains side effects, and defaults to Cancel. Artifact details
are native; the bounded text preview displays plain text, never active content.
Errors are named and announced through a polite live region. The Windows VM
uses a non-interactive SSH session; Narrator and keyboard focus are not qualified.

## W9.9 (swarmstr-5v4ua.61)

The ten-section shell now has a native Workspace page with read-only managed
worktree listing, status and paged unified patches. Full management and
session Changes are W9.10. No browser engine is needed.

- [Windows Terminal v1.25.3551.0](https://github.com/microsoft/terminal/releases/tag/v1.25.3551.0)
  (MIT, 2026-12-22) has native keyboard, IME, theming and accessibility in
  its own host. It is not a published WinUI 3 embeddable control with
  supported unpackaged ARM64/x64 deployment. Extraction would require
  packaging the renderer, XAML/runtime and connection dependencies, plus
  repeating keyboard and UI Automation qualification.
- [Microsoft.Terminal.WinUI3](https://github.com/NikulovE/Microsoft.Terminal.WinUI3)
  is a third-party fork with beta WinUI 3 support and no GitHub release on
  the fork. Unpackaged ARM64, remote byte transport and screen-reader
  operation are not qualified. Do not pin it without those checks.
- WinUI 3 text controls can display patches but do not implement a VT
  emulator. Reimplementation or a new emulator would duplicate parser,
  renderer, IME and accessibility work. DD8 forbids a web fallback.

Decision: no terminal control ships. The manifest records the exception.
G9 manual terminal wide characters, resize, full-screen program, keyboard
and screen reader: **N/A — platform exception**.

## W9.10 — managed worktrees and session Changes

`swarmstr-5v4ua.62`, DD8: WinUI `ContentDialog` for confirmation, `Expander`
for file disclosure, and selectable monospaced `RichTextBlock` runs for diffs.
Bold headers, underlined additions and italic deletions retain the literal
patch markers and don't require a color distinction. Use a native `Pivot`
for the session Changes tab and a read-only `TextBlock` for file content.
No additional component, web view, or worktree-review platform exception.
The unrelated W9.9 Windows terminal exception remains in effect.

Interactive Windows keyboard, Narrator, high contrast, visible paging,
confirmation cancellation, and remote daemon workflows: **NOT RUN**.
