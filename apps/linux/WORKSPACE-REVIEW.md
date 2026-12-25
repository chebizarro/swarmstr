# Linux workspace component and accessibility review

W5.1: `swarmstr-5v4ua.22`. Accessibility evidence for `swarmstr-guvx`.
This is the in-tree record; the Beads entries were not modified.

## DD8 component evaluation

| Need | Choice | Why |
| --- | --- | --- |
| Nine destinations with narrow-window back navigation | `AdwNavigationSplitView`, `AdwNavigationPage`, `AdwBreakpoint` and `AdwToolbarView` | Platform-native split, header bars, back action and focus handling. Under 600 logical pixels the sidebar and detail become separate views. No parallel UI implementation. |
| Fixed section list and dynamic session list | `GtkListBox` and `GtkListView`/`GtkSingleSelection` | Native row activation, list navigation, accessibility roles and selection. The session list uses the existing `GListModel` path, not a Nostr timeline or a synthetic event. |
| Detail routing, connection state and preferences | `GtkStack`, `AdwBanner`, `AdwStatusPage`, `AdwToastOverlay` and `AdwPreferencesDialog` | Native controls and existing Metiq presentation. Sustained connection status is inline and app preferences remain distinct from daemon settings. |

The shell stops at DD8 steps 1 and 3: platform controls and their composition.
Neither the nostrc timeline nor the Grotto signer panels solve workspace
navigation; the signer integration stays in W5.6. No extraction, new reusable
widget, weak dependency, web view or manifest exception is needed. Debian 13
arm64 qualified GTK 4.18.6/libadwaita 1.7.6; Ubuntu 24.04 arm64 qualified GTK
4.14.5/libadwaita 1.5.0. Both built the Meson desktop target.

## GNOME HIG review

- [Sidebars](https://developer.gnome.org/hig/patterns/nav/sidebars.html): nine top-level destinations use a sidebar, with Chat revealing its session list. Daemon selection stays in the sidebar header.
- [Adaptive layout](https://developer.gnome.org/hig/guidelines/adaptive.html): the window uses a native split-view breakpoint and a single detail stack. Long capability summaries are scrollable and text wraps; the selected binding is identified in the detail header.
- [Keyboard](https://developer.gnome.org/hig/guidelines/keyboard.html) and [accessibility](https://developer.gnome.org/hig/guidelines/accessibility.html): text labels are exposed on section rows and icon-only controls have accessible names. Window close and Quit remain separate, with Ctrl+W and Ctrl+Q.
- [Writing style](https://developer.gnome.org/hig/guidelines/writing-style.html): section names are short, setup commands use ellipses, and a missing daemon build reports “Not yet available.” Capability support does not imply the corresponding page or mutation is implemented.

`RoutesAndFocus` exercises all nine actual list rows at 420 × 560, verifies
focus and GTK accessible labels, activates each row, and asserts detail
navigation in the collapsed split. It also tests that an advertised method
cannot enable a feature without a qualified build. This is GTK fixture
evidence, not a screen-reader pass.

In a separate Ubuntu 24.04 Xvfb/DBus session at 420 × 560, the installed-style
app exported the `Workspace Sections` list and all nine named list items on
AT-SPI. The Orca 46.1 run did not confirm spoken focus or the keyboard
round trip: the headless session reported missing/stale AT-SPI objects and a
bus connection error. Record this as **partial accessibility evidence**;
complete an interactive Orca and keyboard pass (including Chat’s session list
and the collapsed split’s Back action) under `swarmstr-guvx`. No high-contrast
or other platform screen-reader pass is claimed.

## Lifecycle evidence

The Meson workspace suite uses two independently authenticated loopback
WebSocket fixtures, not a production daemon. It holds a reply across a
same-session-key daemon switch, observes a hidden-window subscription, waits
for both contexts to drain on Quit, and emits a network-monitor event across
transport reconnection. Existing controller tests are unchanged. The opt-in
node, signer, remote transport, and later daemon feature pages are not
qualified by this review.

## W7.2 Connections (swarmstr-5v4ua.39)

The page uses libadwaita preferences groups (boxed lists), action and
entry rows, and AdwAlertDialog with Cancel and an explicit destructive
response. Native widgets retain keyboard, theme, and AT-SPI behavior. GTK has
no QR encoder: Debian's existing libqrencode dependency encodes locally;
a GTK picture displays the raster with an accessible name, and a phone pairing
code is available as a text alternative. No custom widget or web view is
needed. Device tokens have rotate and revoke actions; node removal is the
only node credential revocation RPC.

## W7.6 management surfaces — swarmstr-5v4ua.43

DD8 step 1: GTK labels, boxes and buttons provide the job list, history,
artifact details, health, usage and doctor checks. The libadwaita alert names
the job and defaults to Cancel; the action cannot be undone. Artifact text
previews are bounded, selectable, plain GTK labels, never active content.
Errors and check statuses are readable as text. No additional toolkit,
extracted component, or web renderer is used. The automated cases do not
qualify hands-on keyboard or assistive-technology behavior.

## W9.9 — Terminal (swarmstr-5v4ua.61)

GTK and libadwaita do not ship a VT emulator. Select
[GTK4 VTE](https://gnome.pages.gitlab.gnome.org/vte/gtk4/class.Terminal.html)
(LGPL-3.0-or-later, Debian 13 arm64 build 0.80.1). VTE supports raw feed,
native commit and cell dimensions, scrollback, and GTK accessibility.
It does not spawn a local shell. GTK text controls cannot emulate VT
screen modes and composed text views would duplicate terminal parsing,
shaping, screen state and accessibility. No extraction or web view is
needed. Native release producers require the GTK4 VTE package (not GTK3 VTE).

G9 manual checks (GTK4/Wayland interactive desktop):

| Check | Result |
| --- | --- |
| Wide characters and split byte stream in the visible widget | NOT RUN |
| Resize and redraw after changing the window size | NOT RUN |
| Full-screen terminal program | NOT RUN |
| Keyboard navigation and screen reader | NOT RUN |

Headless GTK tests cover the offset-to-renderer seam and shell routing;
they do not replace an interactive terminal or accessibility pass.

## W9.10 — managed worktrees and session Changes

`swarmstr-5v4ua.62`, DD8: use GTK 4 toolkit controls and libadwaita confirmation
alerts. `GtkTextView` and native text tags distinguish hunk headers, additions
and deletions by weight, underline or italic (not color alone). The view is
non-editable and selectable; `GtkExpander` groups each file, and a button
requests the next daemon page explicitly. GtkSourceView 5 would add a dependency
and editing facilities that this read-only unified patch does not need. No new
component, platform exception, or web view. The Changes tab renders only the
RPC's touched files, not the workspace browser or a Git diff.

Interactive GTK keyboard, screen reader, contrast, narrow-window layout,
confirmation cancellation, and remote daemon workflows: **NOT RUN**.
