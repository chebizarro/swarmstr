# W7.1 Settings: WinUI 3 component evaluation

**W7.7 DD8 evaluation.** A workspace `Button` opens a WinUI `ContentDialog` only on request. `ScrollViewer`, `CheckBox`, `TextBlock`, `ComboBox`, and `Button` provide the review list and conflict choices. Inline buttons and labels mark pending settings and task fields. Native controls and composition (steps 1 and 3) cover the requirements; no custom control or web exception is needed.

DD8 steps 1 and 3 fit: a native scrolling form with labeled WinUI 3 ToggleSwitch, ComboBox, TextBox and PasswordBox controls. A ContentDialog with Cancel as the default action handles destructive confirmation and exposes restart preflight counts. No web view, external control, or exception is needed.

Typed settings hold a connection-fenced, in-memory draft. An invalidation reads a fresh projection without promoting the revision until review. The credential editor lists only names of secret-kind entries and preserves known host restrictions when replacing a value; association is a separate conditional operation. Before requesting restart, the binding stops drain admission, waits for admitted work, and rejects any new outbox frame at the database worker's dispatch boundary.

ARM64 tests cover draft review, admission and the drain barrier. SSH tests run in Session 0 and cannot qualify interactive Narrator, narrow-window layout or a live credential form against a production provider.
