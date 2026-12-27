# Native onboarding component evaluation (W8.2)

Bead: `swarmstr-5v4ua.47`. Applies [DD8](desktop-component-policy.md) to the [DD3 setup flow](../plans/metiq-desktop-app-2026-12-24.md#dd3-desktop-onboarding-and-supervisor-ownership).

| Platform | Selected native controls | Fit |
|---|---|---|
| Linux | libadwaita `AdwDialog`, `AdwNavigationView`, `AdwStatusPage` and `AdwPreferencesGroup`, with GTK buttons and a spinner | The dialog provides adaptive presentation and keyboard dismissal; header titles identify the phase, preference rows label the inputs, and the body scrolls at small sizes. |
| macOS | SwiftUI sheet, `NavigationStack`, grouped `Form`, toolbar cancellation and `ProgressView` | Preserves the owning window and uses system focus order, field labels, secure input and standard Escape dismissal. |
| Windows | WinUI 3 `ContentDialog`, scrollable stack, labelled form controls, `ProgressRing` and inline `InfoBar` | A modal task with explicit steps does not need shell navigation. The heading identifies the phase, while errors remain alongside the recovery action. |

The platform toolkits and compositions of their built-in controls meet the need. No new reusable component, extra dependency or manifest exception is needed. A web view is not eligible: onboarding is a native route and handles private setup and pairing material. All three presentations leave setup state with the daemon before seal and use the DD3 activation marker and sealed identity afterward. The service is managed through the separate verified service controller; the UI does not change daemon configuration to recover from a supervisor failure.
