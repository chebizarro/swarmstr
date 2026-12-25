# W5.2 macOS workspace: DD8 component evaluation

Issue: `swarmstr-5v4ua.23`. This is the record for the issue owner to attach; the implementation run was instructed not to write to Beads.

**Decision: platform controls (DD8 step 1).** Use the macOS 15+ system SwiftUI toolkit: `WindowGroup` for independent windows, `NavigationSplitView` with native list selection for the nine sections, and `Picker`, `Form`, `LabeledContent`, native buttons, sheets and alerts for profile selection and scoped actions. Keep the existing SwiftUI `Settings` and `MenuBarExtra`, and AppKit application termination handling. The views compose the system controls directly; `WorkspaceState` and `DaemonContext` are application models, not reusable widgets.

The native controls provide semantic labels, keyboard focus, system appearance and VoiceOver integration without a separately packaged library or a second rendering engine. The app supplies text alongside icons for route names and connection state; it does not convey availability by color alone. Split navigation adapts using the system control. The shell handles gateway state in Swift; it exposes no gateway credentials to web content. No third-party, extracted, weak, or embedded component was needed, so no manifest platform exception is requested.

## Accessibility evidence

VoiceOver and narrow-window keyboard/focus qualification (`swarmstr-4b9z`): **NOT RUN**. The automated tests exercise app state, not accessibility. For the manual pass, use an isolated test account and paired test daemons: verify sidebar announcement and selection, profile picker, session picker, composer, confirmation dialogs and return focus; repeat with a narrow window and two workspaces on different profiles. Confirm that unavailable/denied/disconnected labels are announced and that closing one window leaves the other usable. Attach the OS/build, observations and pass/fail to `swarmstr-4b9z`.

## W7.2 Connections (swarmstr-5v4ua.39)

SwiftUI Form, Section, labeled rows, buttons, text inputs, alerts and confirmation
dialogs cover the page with system focus, theming and accessibility. Core Image's
system QR generator produces a local raster shown in a native Image with an
accessible label; the phone code offers a text alternative. No external component,
custom reusable widget or embedded web view is needed. Node removal revokes node
credentials; the gateway has no separate node-token rotation or revocation RPC.

## W7.6 management surfaces — swarmstr-5v4ua.43

DD8 step 1: SwiftUI forms, disclosure groups, buttons, a sheet, a confirmation
dialog and labelled values cover the four surfaces. The routine confirmation
names the job and describes the immediate side effect. The library opens an
artifact's details in a native sheet; it does not execute or render untrusted
active content. Diagnostic status is readable as text, not color alone.
No extracted, third-party, or web component is needed. Hands-on VoiceOver
and keyboard qualification is not included in the automated projection tests.

## W9.9 — Terminal (swarmstr-5v4ua.61)

SwiftUI and AppKit do not ship a VT emulator. Use
[SwiftTerm 1.21.0](https://github.com/migueldeicaza/SwiftTerm/releases/tag/v1.21.0)
(MIT, 2026-12-01), pinned by SwiftPM. Its AppKit TerminalView accepts raw
bytes, supplies keyboard/IME and resize callbacks and has a native
accessibility service. It is an in-process library with no daemon
credentials; the app ignores host-requested link openings and clipboard
writes. Metiq uses the default CoreText renderer, not Metal rendering.
A text view cannot handle screen modes or byte-split UTF-8, and Apple
Terminal/iTerm2 are applications rather than supported embeddable
remote-stream controls. No extraction or web content is needed.

G9 manual checks (not inferred from automated coverage):

| Check | Result |
| --- | --- |
| Wide characters and split byte stream in the visible widget | NOT RUN |
| Resize and redraw after changing the window size | NOT RUN |
| Full-screen terminal program | NOT RUN |
| Keyboard navigation and VoiceOver | NOT RUN |

Automated replay results test the byte-to-renderer seam, not the visible
widget or assistive technologies. A source-built daemon receipt is recorded
in the desktop feature manifest notes.

## W9.10 — managed worktrees and session Changes

`swarmstr-5v4ua.62`, DD8: SwiftUI tabs and disclosure groups, a native
confirmation dialog, and selectable `Text` backed by `AttributedString`.
Use monospaced text, literal unified-diff markers, bold hunk/file headers,
and addition/deletion colors. File boundaries are native disclosure groups;
paging is explicit. Neither an editor nor a web view is needed. No new
component or platform exception. The Changes tab uses only touched-file data
and opens file content as selectable, read-only text.

Interactive keyboard, VoiceOver, contrast, file paging, confirmation
cancellation, and remote daemon workflows: **NOT RUN**.
