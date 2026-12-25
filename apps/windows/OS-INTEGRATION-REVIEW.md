# W8.3 OS integration — Windows (DD8)

Use the Windows shell notification area and native popup menu, not a
custom WinUI window, managed tray package, or web view. The WinUI top-level
HWND receives the shell's TaskbarCreated broadcast and re-adds its icon before
attempting to set NOTIFYICON_VERSION_4. Without a tray it activates a regular
window at app login and minimizes, rather than hiding, on Close.

Use Windows App SDK AppNotificationManager for the unpackaged desktop app.
The data contains only the destination and profile; the existing workspace
checks current grants and the current read projection before navigating.
Use the current user's Run key for explicit app login opt-in; this never calls
the W8.1 service task adapter. The tray service command only asks for status.

Interactive checks: verify Explorer restart, tray navigation, login
registration and removal, and toast display and activation in a user session.
The ARM64 build and xUnit suite alone do not exercise Explorer.

## W8.4 Quick Entry, links and palette (DD8)

Use WinUI's native ContentDialog, ListView, ComboBox, TextBox and keyboard
accelerators. RegisterHotKey is scoped to the existing subclassed HWND;
conflict leaves the menu and Ctrl+Shift+J available. Use MSIX manifest protocol
registration, or the Windows App SDK protocol registration for an unpackaged
build. The App SDK redirects warm protocol activations to the profile writer.
No custom widget, pinned weak component, extraction or WebView is needed.

Manual (NOT RUN in Session 0): real registration and conflict in the interactive
desktop, plus cold and warm URL dispatch from an installed package and an
unpackaged build.

## W9.11 Talk (DD8, swarmstr-5v4ua.63)

WinUI controls and Windows SDK 26100 AudioGraph cover audio without a new
widget or embedded web view. Use Communications processing and require an
endpoint that reports acoustic echo cancellation; do not silently substitute
raw capture. Record denial or an unsupported endpoint without starting a turn.

G9 manual hardware checks: speaker echo cancellation — NOT RUN; latency —
NOT RUN; barge-in feel — NOT RUN; device change mid-session — NOT RUN;
denied microphone then Settings — NOT RUN. SSH is non-interactive and the VM
has no qualifying audio devices.

An independent opt-in Talk shortcut reuses the W8.4 registration. RegisterHotKey sends presses only, so this is labeled as a toggle: press again to end the turn.
If registration is denied, unavailable, or in conflict, hold F8 in an open
Talk session. Shortcuts never open a microphone session on their own.

While playing assistant audio, the echo-processed input goes only to an
on-device PCM activity detector. A voiced run cancels output once; it does not
upload microphone frames or start a turn. Settings exposes the typed, bounded
barge-in sensitivity, and the nonsecret Read Aloud provider and voice defaults.
