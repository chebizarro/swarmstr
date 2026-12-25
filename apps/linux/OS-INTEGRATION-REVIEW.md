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

## W8.4 Quick Entry, links and palette (DD8)

Use GTK search entry, list box, dropdown and text view in native transient
windows, with application accelerators and existing GMenu actions. GTK does
not provide a desktop-global accelerator: use the
[GlobalShortcuts portal](https://flatpak.github.io/xdg-desktop-portal/docs/doc-org.freedesktop.portal.GlobalShortcuts.html)
through GDBus, not compositor-specific key grabs. The backend may change the
suggested trigger; absence, denial, an unbound shortcut or session closure
leaves the menu and Ctrl+Shift+J available. Neither a custom widget, an
extraction from another app, a weak dependency nor a web view is needed.
The desktop file uses %u to preserve the launch argument for strict parsing.

Manual (NOT RUN): exercise real registration/denial/conflict on a session with
a GlobalShortcuts backend; dispatch a metiq link from the installed desktop
file into cold and running instances.

## W9.11 Talk (DD8, swarmstr-5v4ua.63)

GTK controls supply the talk surface. GStreamer appsrc/appsink with PipeWire
and webrtcdsp/webrtcechoprobe is the maintained native audio stack, not a
replacement widget. Optional build dependency: `libgstreamer-plugins-base1.0-dev`
(`gstreamer-app-1.0`); runtime: `gstreamer1.0-pipewire`,
`gstreamer1.0-plugins-base`, and `gstreamer1.0-plugins-bad` with WebRTC DSP.
The native CI build requires these dependencies and checks the dynamic link
and the PipeWire and WebRTC DSP elements. No raw, unprocessed
capture fallback and no web view.

G9 manual hardware checks: speaker echo cancellation — NOT RUN; latency —
NOT RUN; barge-in feel — NOT RUN; device change mid-session — NOT RUN;
denied microphone — NOT RUN. The CI container has no audio device.

An independent opt-in Talk shortcut reuses the W8.4 registration. The portal sends Activated and Deactivated for hold-to-talk.
If registration is denied, unavailable, or in conflict, hold F8 in an open
Talk session. Shortcuts never open a microphone session on their own.

While playing assistant audio, the echo-processed input goes only to an
on-device PCM activity detector. A voiced run cancels output once; it does not
upload microphone frames or start a turn. Settings exposes the typed, bounded
barge-in sensitivity, and the nonsecret Read Aloud provider and voice defaults.
