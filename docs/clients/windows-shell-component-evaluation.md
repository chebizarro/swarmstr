# Windows shell component evaluation

Row: `swarmstr-jpp4x`. Windows only; see [DD8](desktop-component-policy.md).

| Need | Decision | Rationale |
| --- | --- | --- |
| Navigation | WinUI 3 `NavigationView`, `NavigationViewItem` and `SymbolIcon` | A 184-DIP open pane fits the route labels. Below 680 DIPs the pane uses a 48-DIP icon rail with named items and tooltips; the menu still opens the labeled pane. The stock template provides keyboard navigation, selection, automation and theme-aware focus. |
| Settings cards | WinUI 3 `Expander`, `StackPanel`, `TextBlock` and `InfoBar` | The shipped control handles disclosure, focus and automation. Plain app composition adds a wrapping title and explanation, with one outer scroll surface. Configuration, credentials, account, signer, wake word and offline storage are separate sections. Relay chat is a peer section in experimental builds only; it still uses the same saved signer and lifetime. |
| Page titles, actions and forms | `TitleTextBlockStyle`, `CommandBar`, `AccentButtonStyle`, native form controls and `ContentDialog` | Standard heading semantics, persistent access to the shell command overflow, one accent action per form, and vertical reflow instead of wide rows of fields and buttons. Native theme resources supply color, including for contrast themes; the app uses WinUI high-visibility focus. |

These controls ship in the already pinned Windows App SDK (`1.8.260921001`). `CommunityToolkit.WinUI.Controls.SettingsControls` is neither an existing dependency nor a prior DD8 selection for this row. Its SettingsCard/SettingsExpander would add package and ARM64/x64 release surface without providing behavior the WinUI composition needs. No Toolkit package, custom control, web view, or manifest exception is introduced. No Beads write was made.

Round 2 keeps the same DD8 decision. The shared WinUI command bar owns profile selection and connection state. Chat composes a `ListView`, a searchable session column and a conversation pane; narrow windows show one pane at a time and provide a back action. Agent selection uses `ContentDialog` and the existing gateway grant. Overview uses native themed card surfaces and a shared refresh command. Distinct page commands are kept out of the scrolling content so their position does not change with the page state.
