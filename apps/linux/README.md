# Metiq native Linux desktop

Build the GTK 4.14+, libadwaita 1.5+, GLib 2.80+ application and C gateway
client with Meson. The app is installed as `metiq-desktop` (application
ID `org.metiq.Desktop`). Optional libportal enables login launch on
desktops that support the background portal.

```sh
meson setup apps/linux/build apps/linux -Ddesktop=enabled
meson compile -C apps/linux/build
meson test -C apps/linux/build --print-errorlogs
```

Open **Daemon Profiles** to add and trust a daemon. For D8 local setup,
choose that daemon's same-user, mode-0600 bootstrap JSON with
`gateway_ws_token` and confirm the literal loopback endpoint. After pairing
only the device credential is used. An authorized operator can alternatively
issue a setup code using `device.pair.code` (grant `operator.read`,
`operator.write`, `operator.approvals`, and `operator.questions`). A daemon
with neither a readable configured token file nor an authorized code
issuer cannot pair through the app; there is no anonymous pairing-event
subscription on the authenticated gateway.

The daemon's control ACL remains independent. The app neither starts a
daemon nor changes that ACL. See the
[manual checklist](../../docs/clients/linux-app-manual-checklist.md) for
disposable-account testing and the [app-state contract](../../docs/clients/native-app-state.md)
for lifecycle semantics.

## Identity

The **Gateway Device Key** dialog shows the selected profile’s Ed25519 device
fingerprint. Rotate and pair creates a fresh profile and goes through the same
D8 trust prompt as initial pairing. Local deletion drains the gateway client
and removes its device key and token; revoke the old daemon registration
separately.

The desktop service verifier uses OpenSSL and libarchive (`libssl-dev` and
`libarchive-dev` on Ubuntu, `openssl-devel` and `libarchive-devel` on Fedora).

Desktop memory sync uses libqrencode for QR rendering and ZBar (`libzbar-dev` on Ubuntu, `zbar-devel` on Fedora) for QR image import.

Add `-Drelay_chat=enabled` with libqrencode and the static nostrc SDK from
`linux-native` (pinned to `00f57699da3ae067924b71dc1e54d30b29580eba`).
The signer adapter consumes `nostr` and `nip46` through pkg-config. The UI
links `grotto-panels-0` from a checksummed, offline Meson wrap of the same
commit. No shared nostrc library or Grotto daemon is required at runtime
unless the operator explicitly selects a local signer.
The license notices install under `share/doc/metiq-desktop`.

The **Nostr Signer** dialog can connect to a
running local NIP-55L signer, pair with a remote NIP-46 signer, or use a
profile-scoped Secret Service Nostr key. Remote credentials live only for the
app session. The Nostr key is distinct from the gateway key; selecting a
signer does not change gateway authorization or enable relay-chat transport.
The C signer adapter implements the relay-chat callbacks. Run remote or D-Bus
callbacks on a non-UI relay-chat owning context: an approval may block until
its deadline. Disconnect locally, then revoke any remembered grants at the
external signer if needed.

**DD8 (swarmstr-5v4ua.27):** GTK/Adwaita controls still handle connection and
confirmation; neither toolkit offers a Nostr identity view. The maintained
Grotto Panels 0.1.2 (MIT, GTK 4.14/libadwaita 1.5) Identity view provides a
native, accessible public-key display. Metiq projects only the selected
signer's public npub into it. Backup, app approvals, activity and remote
hosting belong to the signer, not Metiq. No new widget, web view, or
management transport is needed. The Grotto smoke mounts all four templates
at a 360px window width; it is not a manual screen-reader pass.

The local wrap is reproducible without building or modifying nostrc:

```sh
pin=e56af6891c4337e0f78ed6327a5d5f6afefbe2de
git -C /path/to/nostrc archive "$pin" LICENSE gnome/grotto-panels/LICENSE \
    gnome/grotto-panels/src gnome/grotto-panels/include/grotto-panels-0 \
    gnome/grotto-panels/data | gzip -n -9 > /tmp/grotto-panels-e56af689.tar.gz
cmp /tmp/grotto-panels-e56af689.tar.gz apps/linux/subprojects/packagefiles/grotto-panels-e56af689.tar.gz
```

The wrap contains no Metiq or modified upstream implementation code; its
separate build recipe selects the widget library (not Grotto's Control1
adapter) and keeps the GResource constructor in the final link.

## Native Metiq gateway client

`src/client/` builds `libmetiq-client`, installs `metiq/metiq-client.h`, and exports the `metiq-client` pkg-config entry. It uses GLib/GIO, libsoup3, Jansson, libsodium and libsecret, without linking Go. It follows Groundhog's libsoup and owning-main-context pattern without linking nostrc: the gateway does not use nostrc's relay transport or Nostr signers. The identity module uses libsodium and decodes fixed-length public NIP-19 npubs for the FIPS vectors. It does not dial a FIPS overlay.

```sh
meson setup apps/linux/build-client apps/linux -Ddesktop=disabled
meson test -C apps/linux/build-client --print-errorlogs
bash scripts/client-conformance.sh c
```

The C gate runs vectors and codec checks, shared traces against scripted sockets, and the real isolated daemon against a fixture relay and model. Go orchestrates the fixtures; C owns all native client connections. The test vault is in memory and the daemon uses a private profile with `secret_backend: {type: none}`.

## GTK integration boundary

- Keep one `MetiqClient` per immutable endpoint and credential reference. Construct and use it on one thread with the owning thread-default `GMainContext`. Changing the trust identity requires a different credential reference. Creating a missing device key requires explicit consent. Bootstrap redemption only succeeds after storing the returned token.
- `hello` exposes grants and features without returning the device token. Calls require an advertised method and policy descriptor, and return the full response, including gateway errors. Literal loopback is required for plain WS. WSS uses system PKI and requires libsoup with an aggregate-message limit. Proxies, redirects and compression are disabled. Older libsoup versions enforce the decoded-message ceiling after native reassembly and are loopback-only.
- Subscribe before fetching state. Connect to `available` and drain with `pop`; also drain immediately after subscribe finishes. Loss or overflow invalidates the generation and queued pushes. The caller decides when to dial again; the library applies exponential backoff after transient losses and never replays sent work.
- Carry generation IDs through deferred work. Check `is_current` before applying callbacks to a model. Canceling a waiter does not cancel server work. Call `close_async` to await local transport and vault/dial drain before exiting.
- `MetiqChatPreview` handles sequence gaps, replacement and first terminal for one run. `metiq_history_params` selects the previous same-session cursor when advertised. The desktop controller in `src/app/` owns the selection epoch and invalidation/reconciliation logic. Relay chat and signer selection are separate integrations.

### Encrypted desktop cache

Desktop builds require SQLCipher 4.14.0 / SQLite 3.51.3 or newer. Install
`libsqlcipher-dev`, `libssl-dev` and Tcl; Meson uses the pinned SQLCipher
fallback when the distribution's package is missing or too old. Cache keys
are held by Secret Service. See [the desktop store notes](../../docs/clients/desktop-store.md).
