# Metiq for Linux: manual QA and GNOME HIG review

Record the commit, architecture, GTK/libadwaita versions, session (Wayland or
X11), theme, and result of each scenario. Automated fixture results do not
qualify GNOME integration, the production login vault, or accessibility.

## Set up a disposable desktop session

Use a dedicated test account or VM with a disposable Secret Service
collection, not an operator's existing vault. Run a built daemon with an
isolated HOME/XDG, `secret_backend: { "type": "none" }`, a private
`0600` bootstrap file, a literal loopback WS listener, and only a local
fixture relay and provider. Keep the default owner-only control ACL for the
first-run Chat check. Never use production keys,
tokens, providers, relays, or an operator's `~/.metiq`.

Build with `meson setup apps/linux/build -Ddesktop=enabled apps/linux`,
then `meson compile -C apps/linux/build` and
`meson test -C apps/linux/build --print-errorlogs`. Launch
`apps/linux/build/src/app/metiq-desktop` inside that disposable session.
The separate `metiq-gtk-smoke` binary uses a synthetic in-memory vault; do
not use it to qualify Secret Service. For signer QA, stage the pinned nostrc
build as in `linux-native`, install libqrencode, and add
`-Drelay_chat=enabled`. Keep the private bus and home in place for the entire
run. Do not connect to an existing local signer or a public relay.

Pairing (via **Connect to a Daemon** or the setup helper) registers the device
and issues a scoped credential. On the default daemon, select Chat and send
without editing the ACL. For a sensitive operation denied by the control ACL,
open **Gateway Device Key** and give the public fingerprint to the daemon
administrator. The administrator can add a `control.admins` entry with
`device_id` (not `pubkey`) and the exact sensitive methods to authorize, then
reload or restart the daemon as required. The granted scopes and any user-role
ceiling still apply; a sensitive denial does not require re-pairing.

## Scenarios

| Area | Exercise | Expected |
|---|---|---|
| First run | Open with no profiles. Open Add Daemon, inspect the address and bootstrap file, then cancel. | No identity, profile, request, or vault item before confirmation. |
| Local trust | Pair with the fixture's private bootstrap file. Quit and reopen without access to the bootstrap file. | Pairing issues and redeems a bound setup code; later connections use the saved device credential only. |
| Invalid local trust | Try a symlink, FIFO, wrong mode, missing file, foreign-owned file, non-loopback endpoint, or credentials embedded in the URL. | No invalid file read or unsafe dial. Setup-code entry requires an authorized operator; no silent local approval. |
| Vault and permission | Lock the disposable vault, deny unlock, and reconnect. Separately revoke the device token, then restrict daemon scopes/ACL. | Locked/unavailable vault and authorization failure are not success. No replacement device is generated on reconnect. Restricted methods do not acquire new authority. |
| Profiles | Add two profiles and switch during a streamed run or delayed history read, then switch back. | No old profile reply, decision, or transcript crosses the switch; current history reconciles. |
| Chat | Start a chat and inspect provisional output, an empty replacement, tool activity, success, cancellation and error. Switch sessions during a turn. | Provisional text is not committed history; a replacement clears it; one terminal wins; no stale text lands in a different session. Stop Reply is explicit and scoped. |
| Reconnect | Drop the socket mid-turn and restore the daemon. | Banner announces reconnect; unconfirmed output is interrupted; reads reconcile after subscribe. No mutation is replayed. |
| Pending decisions | Create a command approval and agent question; quit, then reopen. Resolve from a second client while the first shows the pending action. Try an expired approval. | Pending rows reconcile from the daemon. No stale approval succeeds locally or gets retried. Quitting does not resolve anything. |
| Status | Open Daemon Status against a compatible daemon and then drop its connection. | Capabilities are daemon-reported; stale diagnostics are not displayed after disconnect. |
| Background | Close the window during a turn and reopen from the launcher. Exercise login-launch settings where a background portal is available. | The connected app keeps receiving events with the window hidden. Portal denial or absence does not prevent normal window activation. |
| Quit | Press Ctrl+Q during a run, then reconnect from another client. | Operator connection closes; the daemon-owned run is not implicitly aborted. Node capture cancellation is a separate 7.4 acceptance check. |
| Version skew | Connect to a daemon without gateway v4 and one with an older optional feature set. | No protocol downgrade, invented actions, or unconditional invocation of an unsupported method. |

## Identity scenarios

| Area | Exercise | Expected |
|---|---|---|
| Local signer | On the private bus, use a disposable Grotto identity. Open **Nostr Signer**, choose **Local Signer**, deny an approval, then reconnect and approve. Stop or replace Grotto and explicitly reconnect. | Denied, expired and no-approval-agent states are not connections; the approved public `npub` matches Grotto. A replacement owner is not silently used. |
| Remote signer | Paste a fixture `bunker://` URI; exercise an `auth_url` with the fake signer. Disconnect, then choose **Remote Signer (QR Invitation)** and scan into the fixture signer. Use a fresh invitation after disconnect. | Requested permissions appear before connection. Browser authorization is explicit and HTTPS-only. The QR is private and disappears after pairing/cancellation. A wrong secret, rejected publish, denial or relay close never reports connected. No gateway credential is sent. |
| Switching and cancellation | Cancel while Grotto is waiting for approval or before the invitation is scanned. Repeat while closing the dialog, switching daemon profiles or quitting. | The old result cannot set a signer on the new profile. Disconnect clears the active identity; signer-side grants must be revoked in the signer. |
| Device Nostr key | Choose **Device Nostr Key (Secret Service)** in a disposable vault. Connect twice, cancel a rotation, then confirm rotation. Repeat for another daemon profile and with a locked vault. | The same profile reuses its key until an explicit rotation; another profile gets a distinct key, and a locked key is never replaced. The displayed `npub` is not the gateway device fingerprint. |
| Gateway device | Compare **Gateway Device Key** to the daemon's device ID. Cancel rotation, then rotate with the D8 prompt and re-pair. Inspect both registrations; revoke the old one independently. Confirm **Delete Key** on a disposable profile and reconnect. | Cancellation changes nothing; rotation has a new fingerprint and no reused token. Deletion removes the local key and token after disconnect; it does not revoke the daemon registration or delete the Nostr key. Reconnect requires explicit pairing. |
| Identity HIG | Use the signer and device dialogs at narrow widths, with keyboard, Orca and high contrast. Exercise long npubs, URL host labels, and the QR. | Focus is visible, status and public identifiers are legible/selectable, instructions do not depend on color, and destructive deletion is not the default response. |

## Human HIG review

| Check | What to verify |
|---|---|
| [Sidebars](https://developer.gnome.org/hig/patterns/nav/sidebars.html) and [adaptive layout](https://developer.gnome.org/hig/guidelines/adaptive.html) | At 1024 × 600 and 360 × 294, reach profile setup, session list/back, prompts, composer, status and preferences. Long daemon addresses, session IDs, and command lines must not force overflow. |
| [Header bars](https://developer.gnome.org/hig/patterns/containers/header-bars.html) | Controls are discoverable, correctly grouped, and leave space to drag; icon-only buttons have tooltips and accessible names. |
| [Keyboard](https://developer.gnome.org/hig/guidelines/keyboard.html) | Tab/Shift+Tab order, Return to send, Escape to dismiss, F10 menu, Ctrl+N, Ctrl+W, Ctrl+Q and Ctrl+,; mnemonics select the advertised control. Return on opening trust UI must not silently pair. |
| [Accessibility](https://developer.gnome.org/hig/guidelines/accessibility.html) | Orca announces the session list and selection, composer, banners, tool activity and pending actions. Check 200% text, dark and high contrast. No state depends on colour alone. |
| [Writing style](https://developer.gnome.org/hig/guidelines/writing-style.html) | Headings and actions use header capitalization; prompts, descriptions, toasts and banner messages read naturally. Server text is treated as plain text, not markup. |
| [Dialogs](https://developer.gnome.org/hig/patterns/feedback/dialogs.html) | The trust decision names the daemon and the source of authority; cancel is safe, controls fit a narrow view, and focus is visible. Approvals require deliberate action. |

7.4 owns node runtime/capture capabilities and cancellation receipts.
The signer adapters implement 6.5's signer seam; the GTK gateway chat view
still uses gateway v4 and does not enable provisional relay-chat kinds.
Remote NIP-46 pairing is session-only and uses the first relay in a bunker URI.
The native gateway client does not yet admit FIPS transport. CLI/service
controls, Linux package-version pinning and previous-daemon skew qualification
are separate from these identity checks.

## Release qualification (phases 8–10)

Record architecture, signed artifact names and versions, service unit/PID, exits and cleanup in [G8](desktop-gates/G8.md). Use an isolated account and user service, a disposable Secret Service collection and non-default loopback ports.

| Scenario | What to verify |
|---|---|
| Install and update | Verify release signatures and exact `.deb` CLI/desktop dependency pairing. Test fresh, then again with a live managed daemon and retained config. Verify the running image, stable pair versions, readiness, and whether same-version reinstall keeps the original PID. Stop the installer at observed staging and activation boundaries in separate runs; verify the retained generation and retry. Roll back with the appropriate package-manager or helper operation; check both versions, service readiness and retained data. |
| Close versus Quit | During a daemon-owned run, close and reopen the window, then use **Quit** / Ctrl+Q. Verify the app exits while the same daemon PID remains active and the run continues. Check the login portal is opt-in, hotkey collisions do not block normal entry and stale deep links cannot act. |
| Accessible release surfaces | Use physical keyboard and Orca in onboarding, install/update messages, Settings and background/restore. Listen for progress, permission errors and return focus; repeat with enlarged text and high contrast. Where enabled, verify terminal focus/resize and escape, unavailable WebKit fallback, microphone denial/device change, and memory graph node/edge/filter navigation and two-device pairing/revocation. Record every unsupported capability separately. |
