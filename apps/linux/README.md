# Native Metiq gateway client

`src/client/` builds `libmetiq-client`, installs `metiq/metiq-client.h`, and exports the `metiq-client` pkg-config entry. It uses GLib/GIO, libsoup3, Jansson, libsodium and libsecret, without linking Go. It follows Groundhog's libsoup and owning-main-context pattern without linking nostrc: the gateway does not use nostrc's relay transport or Nostr signers. The identity module uses libsodium and decodes fixed-length public NIP-19 npubs for the FIPS vectors. It does not dial a FIPS overlay.

```sh
meson setup apps/linux/build apps/linux
meson test -C apps/linux/build --print-errorlogs
bash scripts/client-conformance.sh c
```

The C gate runs vectors and codec checks, shared traces against scripted sockets, and the real isolated daemon against a fixture relay and model. Go orchestrates the fixtures; C owns all native client connections. The test vault is in memory and the daemon uses a private profile with `secret_backend: {type: none}`.

## GTK integration boundary

- Keep one `MetiqClient` per immutable endpoint and credential reference. Construct and use it on one thread with the owning thread-default `GMainContext`. Changing the trust identity requires a different credential reference. Creating a missing device key requires explicit consent. Bootstrap redemption only succeeds after storing the returned token.
- `hello` exposes grants and features without returning the device token. Calls require an advertised method and policy descriptor, and return the full response, including gateway errors. Literal loopback is required for plain WS. WSS uses system PKI and requires libsoup with an aggregate-message limit. Proxies, redirects and compression are disabled. Older libsoup versions enforce the decoded-message ceiling after native reassembly and are loopback-only.
- Subscribe before fetching state. Connect to `available` and drain with `pop`; also drain immediately after subscribe finishes. Loss or overflow invalidates the generation and queued pushes. The caller decides when to dial again; the library applies exponential backoff after transient losses and never replays sent work.
- Carry generation IDs through deferred work. Check `is_current` before applying callbacks to a model. Canceling a waiter does not cancel server work. Call `close` on quit before dropping the owning reference.
- `MetiqChatPreview` handles sequence gaps, replacement and first terminal for one run. `metiq_history_params` selects the previous same-session cursor when advertised. Per-session models, merging history projections, reconciling invalidations and approvals, daemon-version UX, and GTK/background lifecycle remain 7.1/7.3. Relay pools, gift wraps and NIP-55L/NIP-46 signers remain 6.5.
