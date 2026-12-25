# W7.3 Linux component evaluation

GTK4 labels, buttons and expanders and libadwaita entry rows, clamp and alert
dialogs cover the inventory, native descriptor metadata and actions. A GTK
file dialog chooses the archive; GIO reads bounded chunks asynchronously.
The confirmation uses an explicit cancel response and does not make the
destructive response the default.

This application-specific composition uses DD8 steps 1–3. nostrc relay/chat
widgets do not serve gateway management or descriptor metadata; no
external widget, new library or web view is needed. Xvfb build/tests do not
establish screen-reader, narrow-window or interactive picker acceptance.

## Board-scoped native descriptors

The Boards view composes AdwPreferencesGroup, GtkLabel, GtkButton and AdwAlertDialog. It renders the
installed descriptor description and binding result as plain native text, with
one button per daemon-declared action. An action needs both a granted instance
ticket and the operator write scope. The confirmation lists the concrete
capabilities before calling the existing board grant RPC, which requires
approval scope. A board.changed invalidation reloads the selected board.

This is a composition of toolkit controls (DD8 steps 1–3). No maintained
third-party widget, new reusable component, or isolated web view is needed;
plugin code, frame URLs and gateway credentials do not enter the card.
