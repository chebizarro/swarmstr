# W7.4 tenancy component review — macOS

DD8: SwiftUI's existing toolbar Picker changes the daemon binding. A Form
section with LabeledContent and an alert presents identity and admin roles.
A searchable native Picker in a popover selects the agent for a new session.
Using platform controls preserves VoiceOver semantics, keyboard navigation,
and appearance without AppKit bridging, an additional library, a web view, or
a custom reusable component. No manifest component exception applies.

The identity is read from `users.self`; effective scopes come from the same
connection's grant. Role mutations are explicit and do not change the signed-in
user. The picker cannot modify the active destination or its pinned agent.
Reads and writes are generation-fenced and the outbox receives the conversation
agent, not the new-session selection. Older builds retain their legacy composer.
Manual VoiceOver and appearance checks are separate from package tests.
