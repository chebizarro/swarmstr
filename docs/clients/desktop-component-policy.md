# Desktop component policy (DD8)

Apply [DD8](../plans/metiq-desktop-app-2026-12-24.md#dd8-component-sourcing-and-embedded-web-content)
per platform and UI row. Stop at the first option that meets the need well:

1. A platform control: GTK4/libadwaita, SwiftUI/AppKit, or WinUI 3.
2. A maintained native library for that toolkit, including nostrc widgets and GNOME libraries on Linux.
3. A composition of existing native controls.

If none fits, or the only fit is substandard, deprecated, unmaintained or
prerelease, compare licence-compatible extraction, native reimplementation,
writing a new component, pinning the weak option behind an app-owned
interface, and embedding an isolated web view. Compare accessibility, input,
theming, security surface, maintenance, size, effort and reuse value. A web
view wins only for naturally web content or when the comparison explains why
native implementation is not worth its cost.

## Evaluation record

For any choice outside steps 1–3, record a component evaluation in the row's
Beads issue before review. List candidates with version, licence, last
release and accessibility support, the options weighed, and why the chosen
one wins. Read APIs against the actual need, spike unclear fits, and check
packaging on each target distribution. DD8's shortlist is a starting point,
not build qualification. Record each choice in the platform exception field
of `docs/protocols/schema/gateway-v4/desktop-features.json` (W1.2) with the
evaluation issue ID. An exception on one platform does not authorize another.

## Where components live

Keep extracted, reimplemented and new components outside app source. Propose
reusable Nostr-facing or GTK/GObject components upstream in nostrc:
`nostr-gtk` for widgets, `nostr-gobject` for nonvisual services, core libraries
for primitives. Consume them through the pinned nostrc commit. Otherwise use
a standalone package: a Meson subproject under `apps/linux/subprojects/`, a
Swift package under `apps/macos/Packages/`, a class library with a NuGet
package under `apps/windows/Packages/`, or a separate repository. Use only its
public API. The package has no dependency on Metiq types and has its own tests,
example, licence and README. Retain extraction attribution and licence, and
record the source commit. Name the destination in Beads and track an upstream
offer once stable.

## Web views are content components, never the app

Keep shell and navigation, chat timeline and composer, approvals, questions,
settings, tasks, routines, onboarding, status item and menus, notifications
and dialogs native. Never embed the daemon Control UI to replace a native
page. Eligible web content includes HTML canvases, board `html` widgets,
MCP app views, static HTML from `sessions.files.preview`, and HTML artifacts.
Non-web content such as a diff or graph requires the comparison above.
Windows terminal has no web view fallback.

Use optional WebKitGTK 6.0 (`webkitgtk-6.0`, not `webkit2gtk-4.1`), `WKWebView`,
or WebView2 Evergreen respectively. Linux uses a Meson feature and Windows
detects the runtime at startup. Without the engine the app still runs and the
affected surfaces show as unavailable.

- Native code makes all gateway calls. No bearer, device token or setup code
  enters the view in a URL, header, cookie, storage or injected script.
- Use a per-view ephemeral `WebKitNetworkSession`, nonpersistent
  `WKWebsiteDataStore`, or WebView2 profile deleted with the view. Verify the
  profile hooks on the pinned WinUI control before relying on them.
- Use a custom scheme or loaded string with restrictive CSP. The sole
  exception is the ticketed `/__metiq__/board/` HTML frame, with daemon CSP
  and ticket checks.
- Cancel main-frame navigation off-origin. Open validated links externally.
  Deny new windows, downloads, camera, microphone, geolocation and clipboard
  read. Deny network by default; permit only daemon-granted origins for the view.
- Enable scripts only for content kinds that need them (boards and MCP apps).
  Disable scripts for static previews and for canvases unless the daemon
  declares otherwise.
- Use one named message channel with origin and frame checks, strict schema
  and allowlisted verbs. Each verb maps to a manifest feature and is
  authorized against the current native grant. No generic RPC bridge.
- Support keyboard and screen readers, without trapping or stealing focus.

Qualify each platform in W9.6 with `WebComponentCannotReadCredentials`,
`WebComponentNavigationLocked`, `WebComponentNetworkDeniedByDefault`,
`WebBridgeRejectsUnknownVerb`, and keyboard and screen reader checks.
