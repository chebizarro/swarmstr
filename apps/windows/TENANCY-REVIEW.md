# W7.4 tenancy component review — WinUI

DD8: reuse the profile ComboBox and use native TextBlock, TextBox, ComboBox,
Button and ContentDialog controls. Filtering and selecting an agent are
separate from creating a session. Role actions name the affected user and
use an explicit dialog. The native controls supply UI Automation, keyboard
focus and high-contrast theming; an additional library, web view or a custom
reusable component does not add a needed capability. No manifest component
exception applies.

The window resets the draft when its daemon or conversation changes, not when
the agent picker changes. The conversation's captured agent travels with
legacy sends and durable rows. The badge and role reads are bound to the
current daemon connection, and role edits do not impersonate the target.
Session 0 builds and tests do not constitute interactive Narrator or UI review.
