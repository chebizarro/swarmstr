# W8.3 OS integration — macOS (DD8)

SwiftUI MenuBarExtra and SF Symbols supply the menu and five states; the regular
WindowGroup remains the launch and Dock fallback. UserNotifications supplies
native, explicitly enabled notifications. The app login preference uses
SMAppService.mainApp, not the daemon service adapter. The status command reads
the existing local supervisor adapter without changing service state.

Toolkit/OS APIs satisfy these roles; no alternative library, custom widget,
web component, or manifest platform exception is needed. Navigation rechecks
the current daemon's read capability; notification data has no approval selector,
decision or credentials. Command text and transcripts are never shown by the OS.

Interactive checks: OS notification permission and cold launch, status-item
visibility, Dock/window restoration, and login-item approval at login require a
built app bundle in an interactive macOS login session.
