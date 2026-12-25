# W7.3 macOS component evaluation

SwiftUI Form, Section, GroupBox, LabeledContent and native confirmation
dialogs cover the inventory and the three known plugin presentation hints.
The system document picker supplies a scoped archive URL; the gateway owns
staging and scan verdicts. The descriptors are metadata only: they never
install views, execute actions, or receive gateway credentials.

This is a composition of existing native controls (DD8 steps 1–3). No
external widget, custom reusable widget, or web view is needed. VoiceOver,
large type and interactive picker checks are not established by SwiftPM tests.

## Board-scoped native descriptors

The Boards view composes SwiftUI GroupBox, LabeledContent, Button and confirmationDialog. It renders the
installed descriptor description and binding result as plain native text, with
one button per daemon-declared action. An action needs both a granted instance
ticket and the operator write scope. The confirmation lists the concrete
capabilities before calling the existing board grant RPC, which requires
approval scope. A board.changed invalidation reloads the selected board.

This is a composition of toolkit controls (DD8 steps 1–3). No maintained
third-party widget, new reusable component, or isolated web view is needed;
plugin code, frame URLs and gateway credentials do not enter the card.
