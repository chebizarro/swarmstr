# W7.1 Settings: SwiftUI component evaluation

**W7.7 DD8 evaluation.** The workspace presents a nonmodal review button and opens a SwiftUI sheet only on request. A grouped form uses labeled values, toggles, pickers and buttons for selection, discard and compare-and-rebase. Settings and Tasks use the same native label and button composition beside fields. The toolkit covers these surfaces (steps 1 and 3); no custom component or web view is needed.

DD8 steps 1 and 3 fit: a grouped SwiftUI Form combines labeled Toggle, Picker, TextField and SecureField controls. Native confirmation dialogs show destructive actions and the restart preflight counts. No web view, external control, or exception is needed.

Typed settings hold a connection-fenced, in-memory draft. A fresh projection cannot replace a dirty draft or update its save revision until review. The credential editor lists only names of secret-kind entries and preserves known host restrictions when replacing a value. OpenAI association is separate from storage; clearing a stored value can leave a reference that requires replacement. The binding stops admitting outbox dispatches and joins the running drain before sending a restart request.

Swift tests exercise the draft, generated admission rules, and drain barrier. Interactive VoiceOver, narrow-window and provider testing are separate from the automated gate.
