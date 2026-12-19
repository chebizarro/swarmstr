# Metiq for Linux: manual QA and GNOME HIG review

Record the commit, architecture, GTK/libadwaita versions, session (Wayland or
X11), theme, and result of each scenario. Automated fixture results do not
qualify GNOME integration, the production login vault, or accessibility.

## Set up a disposable desktop session

Use a dedicated test account or VM with a disposable Secret Service
collection, not an operator's existing vault. Run a built daemon with an
isolated HOME/XDG, `secret_backend: { "type": "none" }`, a private
`0600` bootstrap file, a literal loopback WS listener, and only a local
fixture relay and provider. The daemon's independent control ACL must admit
the test device; pairing does not grant that ACL. Never use production keys,
tokens, providers, relays, or an operator's `~/.metiq`.

Build with `meson setup apps/linux/build -Ddesktop=enabled apps/linux`,
then `meson compile -C apps/linux/build` and
`meson test -C apps/linux/build --print-errorlogs`. Launch
`apps/linux/build/src/app/metiq-desktop` inside that disposable session.
The separate `metiq-gtk-smoke` binary uses a synthetic in-memory vault; do
not use it to qualify Secret Service.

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

## Human HIG review

| Check | What to verify |
|---|---|
| [Sidebars](https://developer.gnome.org/hig/patterns/nav/sidebars.html) and [adaptive layout](https://developer.gnome.org/hig/guidelines/adaptive.html) | At 1024 × 600 and 360 × 294, reach profile setup, session list/back, prompts, composer, status and preferences. Long daemon addresses, session IDs, and command lines must not force overflow. |
| [Header bars](https://developer.gnome.org/hig/patterns/containers/header-bars.html) | Controls are discoverable, correctly grouped, and leave space to drag; icon-only buttons have tooltips and accessible names. |
| [Keyboard](https://developer.gnome.org/hig/guidelines/keyboard.html) | Tab/Shift+Tab order, Return to send, Escape to dismiss, F10 menu, Ctrl+N, Ctrl+W, Ctrl+Q and Ctrl+,; mnemonics select the advertised control. Return on opening trust UI must not silently pair. |
| [Accessibility](https://developer.gnome.org/hig/guidelines/accessibility.html) | Orca announces the session list and selection, composer, banners, tool activity and pending actions. Check 200% text, dark and high contrast. No state depends on colour alone. |
| [Writing style](https://developer.gnome.org/hig/guidelines/writing-style.html) | Headings and actions use header capitalization; prompts, descriptions, toasts and banner messages read naturally. Server text is treated as plain text, not markup. |
| [Dialogs](https://developer.gnome.org/hig/patterns/feedback/dialogs.html) | The trust decision names the daemon and the source of authority; cancel is safe, controls fit a narrow view, and focus is visible. Approvals require deliberate action. |

7.5-linux owns signer identities and CLI/service controls. 7.4 owns node
runtime/capture capabilities and cancellation receipts. 6.5's relay-chat
library is independent of this app; this UI does not use it. The native
gateway client does not yet admit FIPS transport. Linux package-version
pinning and previous-daemon skew qualification remain release work.
