# W7.5 Tasks DD8 review

**Selected:** GTK/libadwaita first-party controls: GtkDropDown navigation, native buttons and labels, AdwAlertDialog forms and AdwPreferencesGroup cards. The visual order
is desktop state, independent of execution order. Move buttons are available
without a drag gesture. Plugin identity is displayed as native text; HTML,
MCP app and canvas document widgets are placeholders. Frame URLs, tickets,
scripts, web views and external component dependencies are not used.

**Alternatives:** No extraction or maintained third-party widget is needed
for this composition. A new component, weaker external native option or web
view would add lifecycle or accessibility work without filling a gap in the
toolkit. No platform component exception is requested.

**Live subagents:** GtkDropDown, AdwEntryRow and GtkCheckButton in AdwAlertDialog, with native buttons and labels. The selected parent session owns the
list and actions; a task linked to a session can open that list directly.
Lifecycle pushes invalidate the list rather than replacing the authoritative
projection. Read-only operators can inspect the list but cannot steer or
stop. No additional component or exception is required.

**Manual acceptance: NOT RUN.** Keyboard focus, screen reader, narrow
layouts, task editing/cancellation, subagent dialogs and placeholder
presentation have not been exercised interactively.
