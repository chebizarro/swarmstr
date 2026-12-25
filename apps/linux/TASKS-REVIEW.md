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

**Manual acceptance: NOT RUN.** Keyboard focus, screen reader, narrow
layouts, task editing/cancellation flows and placeholder presentation have
not been exercised interactively. Subagent inventory and steer/stop require
an operator gateway contract; the display does not substitute delivery
retry or session abort for subagent control.
