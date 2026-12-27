# Metiq macOS developer app — manual qualification (7.2 and 7.5-macos)

Record macOS/Xcode versions, architecture, app and daemon commits, and PASS, FAIL,
BLOCKED, or NOT RUN per numbered check. Do not record tokens, answers, or real
command content in receipts. CI is not evidence for Launch Services, VoiceOver,
Keychain entitlement, WindowServer behavior, or hardware.

## Setup

From the repo root on macOS 15 or later:

```sh
bash apps/macos/build-app.sh
open "$PWD/apps/macos/.build/Metiq.app"
```

SwiftPM builds the pure Swift executable and tests; the script assembles a
standard `.app` with its checked-in Info.plist. There is no generated project,
signing setup, notarization, updater, helper installation, or daemon autostart.
Choose a fresh output directory (`bash apps/macos/build-app.sh "$PWD/path/Metiq.app"`)
on rebuilds, or remove only the previous developer bundle you own.

Use a disposable macOS user or VM and a dedicated loopback gateway v4 daemon
with a private data directory, `secret_backend: {type: none}`, an isolated local
relay, and a local streaming model fixture. Never run against the operator's
`~/.metiq`, public relays, or login Keychain. Use only an explicitly supplied
same-user `0600` bootstrap JSON file with `gateway_ws_token`. Do not follow
symlinks; use the canonical path (e.g. `/private/var/...`, not `/var/...`).

The production app uses the Data Protection Keychain. If the OS denies an
unsigned/developer build access, record the Keychain and subsequent functional
GUI checks as BLOCKED, not PASS. The app must not fall back to a file or create a
replacement identity. Entitled release qualification belongs to 8.3/8.4.
`bash scripts/client-conformance.sh macos-app` separately builds a daemon and
bundle, starts the executable in headless smoke mode with an in-memory vault and
a fixture relay/model, and checks pairing, device-token reconnect, streaming and
terminal output. It does not open any normal app windows or Keychain.

## Walkthrough

1. **Trust.** Open Metiq with no profiles. Confirm the UI offers local setup and
   does not dial/pair on launch. Cancel the trust confirmation; verify no device
   was created. Reject a hostname, non-loopback URL, or URL with credentials.
   Confirm a valid endpoint and the exact fixture bootstrap file; pair. Check
   Diagnostics for gateway v4, the server version, operator role, and granted
   scopes. Verify the profile JSON contains only the documented fields and no
   credentials. Restart Metiq and verify connection without the bootstrap file.
2. **Fail closed.** Try an unavailable, symlinked or overly permissive bootstrap
   file. Verify the CLI approval instruction and no shared-token connection.
   No pre-admission pairing event or credential delivery is exposed by the current
   gateway; use an authorized operator's setup code with this build's requested
   `operator.read`, `operator.write`, and `operator.approvals` scopes instead.
   Check that a revoked token does not fall back to the shared token. Check the
   separate unsupported protocol, permissions, reconnect, and vault error states.
3. **Isolation.** Pair a second fixture daemon. Switch profiles while the first
   is producing output, then repeat across sessions on the same daemon. Verify
   that no old reply, draft, tool status, or approval can populate or act in the
   new selection. Confirm the app never starts a daemon or contacts a signer
   just because a profile is selected.
4. **Conversation.** Open a session from the sidebar or open a fresh key. Send
   with Command–Return; observe provisional text, tool start/result, and final
   output. Exercise an empty replace delta and an aborted run with the fixture.
   Drop the socket during a run. Observe Interrupted and Reconnecting, followed
   by authoritative history; verify there is no automatic resend. Command–Period
   stops only the selected session and is not equivalent to Quit.
5. **Approvals and questions.** Generate a fixture-only command approval and a
   question. Check command, target, decision labels, and question options. Resolve
   explicitly and verify the daemon's records. Repeat while another client resolves
   or the request expires: a stale action must not grant anything. Quit with both
   requests pending. Relaunch and verify both lists reconcile without any implicit
   answer. For questions with free-form secret answers, verify masked entry.
6. **Background and Quit.** Close the main window, trigger a pending item, and
   reopen via the Metiq menu bar. Verify it arrives without reconnecting. Quit
   during a daemon-owned run via Command–Q or Quit Metiq; verify the connection
   closes without aborting that run or resolving approvals. Capture cancellation
   is exercised at the fake adapter boundary by `quitDuringCaptureReportsCancelled`;
   real capture, OS permissions and node delivery are NOT RUN until 7.4.
7. **Accessibility and appearance.** Test light and dark appearance, Full Keyboard
   Access, and VoiceOver. Check the sidebar, daemon picker, message field, send,
   stop, approval confirmation and questions for focus order, useful labels,
   and status that does not rely on color. Check Command–Comma for Settings and
   check window reopen via the menu bar extra.

See Apple's [keyboards](https://developer.apple.com/design/human-interface-guidelines/keyboards)
and [accessibility](https://developer.apple.com/design/human-interface-guidelines/accessibility)
guidance for the manual checks.

## Identity and Keychain (7.5-macos)

8. **Device custody and trust.** With a signed build using the intended Keychain
   access group, compare the displayed SHA-256 fingerprint with the gateway's
   device ID. Relaunch and confirm it is unchanged. Lock or deny Keychain access:
   confirm there is no fallback and no silent replacement. Confirm a second
   profile and a different access group cannot read the first device's items.
   Check both supported architectures and the release bundle's entitlements.
9. **Rotate, delete and re-pair.** Cancel each destructive prompt and confirm
   nothing changes. Rotate, confirm the fingerprint changes and the connection
   stops, then re-pair with explicit local trust or a fresh single-use setup
   code; verify device-token-only reconnect. Delete and restart: no key/token
   should be recreated until consent to pair again. Revoke the prior device on
   the daemon; deleting a local credential is not remote revocation.
10. **Real signer interoperability.** With disposable accounts, real bunker
    apps and an isolated relay, try a `bunker://` link and scan the generated
    `nostrconnect://` QR with a separate device. Verify the `npub` is the signer’s
    user key (which may differ from its transport key). Exercise approval,
    denial, and an `auth_url` challenge; verify nothing opens automatically,
    the displayed site is correct, and browser completion alone does not grant
    anything. Verify the requested permissions are shown, and `sign_event:1`
    is confirmed only after a correct signature; no test note is published
    by Metiq. Check QR expiry/cancel and switch profiles during an open challenge.
11. **Signer reconnect and removal.** Restart with a saved connection and verify
    explicit reconnect confirms the same `npub`, not a silent identity change.
    Rotate and pair again using a fresh client connection key. Disconnect and
    verify no saved identity returns after restart. Revoke the old connection
    at the signer; local deletion is not signer-side revocation.

The loopback suite covers scripted bunker/QR, relay NIP-42 AUTH, EOSE/backfill,
positive and negative OK, deduplication, signer `auth_url`, and a Go-generated
`nostrconnect` response. The default vault test is in memory. Set
`METIQ_TEST_FILE_KEYCHAIN=1` for `swift test --package-path apps/macos` to run
legacy file-Keychain CRUD in a disposable temporary keychain. It is not
signed-app Data Protection Keychain/access-group evidence.

## Known scope boundaries

This developer bundle supports local gateway profiles. FIPS and relay-chat
profiles are not opened by this app: host FIPS routing and transport admission,
and relay chat/identity integration are separate from the local operator flow.
No native capture commands, canvas surfaces, system notification actions,
local Nostr private-key signing, or service controls are installed. Signed/bundled helpers,
verified self-install and updates remain release work. No transcript, approvals,
questions, or previews are persisted by the app.

## Signed release qualification (phases 8–10)

The developer-bundle limits above are not signed-release acceptance. Use a disposable GUI login, home, Keychain access group, app bundle identifier, launchd label and loopback ports. Record architecture, artifact digests, signing/notarization results, service label/PID, exits and cleanup in [G8](desktop-gates/G8.md). Never open the operator’s installed Metiq bundle or use their vault.

| Scenario | What to verify |
|---|---|
| Install | Verify Developer ID, notarization and bundled helper pairing. Exercise fresh and existing/live installations. Record both stable helper versions and the daemon’s PID/readiness; retain profiles, bootstrap and config. Kill at staging and activation boundaries in separate runs, observe recovery and retry. |
| Update and rollback | Accept a signed Sparkle update in the real app; verify bundle version, signature, relaunch and data preservation. Independently roll back the verified CLI/daemon pair with `metiq update rollback`; verify the restored versions, service and data. Do not expect Sparkle to downgrade the app. |
| Background versus Quit | Close the last window and reopen without dropping a daemon-owned run. Quit via Command-Q (or send an Apple Event to the disposable bundle ID); confirm the app exits and launchd still reports the same running daemon PID. Check login item opt-in, hotkey collision fallback and stale links. |
| Accessibility | Use VoiceOver and Full Keyboard Access, including toolbar, background restore, onboarding, progress, failure and update prompts. Check focus return, dark/light and increased contrast. Where enabled, verify microphone denial and device change, terminal resize and accessible focus escape, web-component keyboard access, and memory graph node/edge/filter navigation and two-device pairing/revocation. Record disabled capabilities explicitly. |
