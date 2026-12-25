# W8.2: macOS onboarding

**DD8 decision:** Use a SwiftUI sheet and grouped Form with Picker,
SecureField and native buttons. The system sheet provides focus, dismissal and
window ownership. AppKit reimplementation or third-party assistant widgets
bring no capability that these native controls lack. No web view, library
exception or new reusable component.

The signed bundle's helper pair must pass W8.1 ownership and signing checks.
The app stores the issued credential in the profile's Keychain binding, then
authenticates again after launchd handoff. The offline default is recorded only
for that binding and does not override an explicit preference.
