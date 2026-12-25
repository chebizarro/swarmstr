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
