# W7.1 Settings: GTK component evaluation

**W7.7 DD8 evaluation.** An `AdwBanner` prompts review after a reconnect; the user opens a native `AdwAlertDialog` with a scrollable list, check buttons for selection, and drop-downs for conflict choices. Inline labels and buttons mark and discard pending settings and task fields. These are stock GTK/libadwaita controls and composition (steps 1 and 3). An automatic modal was rejected in favor of the GNOME HIG persistent banner; no custom or web component is needed.

DD8 steps 1 and 3 fit: GTK switches, drop-downs, entries and password entries compose the daemon's ordered schema fields. Labels are associated with inputs. The form scrolls with the native workspace; libadwaita dialogs confirm credential deletion and restart. This follows the GNOME HIG patterns for labeled controls and destructive confirmation. No web view, separately packaged component, or manifest exception is needed.

The settings surface keeps the original revision and only changed values in memory. It uses the subscription invalidation, requires explicit overlap choices, and never retries a write automatically. The credential editor lists only names of secret-kind entries and preserves known host restrictions when replacing a value. OpenAI association is a separate conditional operation; clearing a stored value can leave a reference that requires replacement. Restart preflight and confirmation precede the binding-local pause; a started outbox operation settles before the request is sent.

The automated matrix and state tests do not replace a keyboard, screen-reader or narrow-window pass against a configured interactive daemon.
