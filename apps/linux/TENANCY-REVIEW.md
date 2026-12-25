# W7.4 tenancy component review — GTK

DD8: keep the daemon profile menu and compose the new sections from native
GTK 4/libadwaita controls. The chat expander keeps agent discovery out of the
composer; a GtkSearchEntry narrows the native buttons before an explicit
Create Session action. Settings uses text, buttons and an AdwAlertDialog for
role changes. These controls supply keyboard focus, accessibility roles and
system theming without a third-party dependency or web view. The action label
identifies the affected user. No component exception or new reusable widget
is needed. See the [GNOME HIG dialog guidance](https://developer.gnome.org/hig/patterns/feedback/dialogs.html).

The manifest and current effective grant gate each operation. User rows are
not read without the admin feature; role names are daemon-configured, and a
clear sends an explicit null. A daemon switch clears the local composer and
invalidates outstanding surface reads. An agent selection is only for creating
a new session; the open session's agent is carried through the composer and
outbox. No user-switch action is registered.

Automated checks cover GTK selection and outgoing RPC parameters, absence of a
user-switch action, late replies on profile changes, grant failures and outbox
namespace isolation. Interactive screen-reader and theme passes are separate.
