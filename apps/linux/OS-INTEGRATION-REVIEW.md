# W8.3 OS integration — Linux (DD8)

GTK 4 has no tray widget; the Background portal does not export a tray menu.
Use the optional [Ayatana GLib StatusNotifierItem helper](https://github.com/AyatanaIndicators/libayatana-appindicator-glib)
with its GMenu-capable host, where that library and host are available. It does
not provide the legacy DBusMenu protocol; a desktop that only supports that
protocol is not qualified for this tray. GTK 3 AppIndicator cannot share the
GTK 4 process, and KDE's KStatusNotifierItem would add a Qt helper and IPC.
Extraction, a custom DBusMenu implementation, an obsolete GTK 3 widget and
an embedded web view add no value on stock GNOME. No custom tray is shipped.

Without a supported host the application opens an ordinary workspace on launch,
including app login; Close minimizes a connected workspace instead of hiding
its only entry point. GNotification and the desktop activation service provide
native notification navigation. The Background portal options change desktop-app
login only, never the daemon service. This follows the [GNOME notification
guidance](https://developer.gnome.org/hig/patterns/feedback/notifications.html)
by reporting selectively and keeping decisions in the application window.

Interactive checks: verify with a compatible tray host and on stock GNOME, and
verify notification cold activation and Background portal consent/revocation on
an installed desktop. These are not implied by the Meson/Xvfb suite.
