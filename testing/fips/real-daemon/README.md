# Real FIPS daemon interoperability

This suite runs two Linux FIPS v0.6.0 daemons with real `fips0` interfaces, an
isolated Nostr relay, and the production swarmstr FIPS transport probe. The gate
checks persistent node identities before and after restart, separate IPv6 adapter
status, signed kind-37195 adverts, peer link formation, `.fips` DNS identity
priming, and bidirectional DM/control delivery and sender rejection.

The relay socket bind and the advert subscription's EOSE arm the fixture before
either node starts. Docker's daemon logs supply core, adapter, DNS and link
readiness. The probe emits `READY` after both application listeners bind and
observes delivery through callbacks. Deadlines bound failures, not success.

## Run

```bash
FIPS_REAL_DAEMON_REQUIRED=1 ./testing/fips/real-daemon/run.sh
```

Without `FIPS_REAL_DAEMON_REQUIRED=1`, a missing image reports a skip. An
existing image with a missing or wrong revision label fails. Override the image
with `FIPS_TEST_IMAGE` and optionally set `FIPS_TEST_PLATFORM` to match its
architecture. Docker needs `NET_ADMIN`, `/dev/net/tun`, and IPv6. Set
`FIPS_DIAGNOSTICS_DIR=artifacts/fips-real-daemon` to preserve bounded logs and
peer/link diagnostics on failure.

The two checked-in `.key` files are public, test-only hex keys. Compose installs
each one as mode `0600` beside `fips.yaml` in that node's private `0700` writable
container directory. Restarts keep that directory and do not replace the key;
Compose teardown removes it. Never use those keys outside the isolated fixture.
The `open` rendezvous policy here is for discovery coverage, not a deployment
recommendation.

## Build the image

In a disposable checkout of `jmcorgan/fips` at
`adff28a104951e4aa68809ae07cf960a15831183`, use the pinned Rust toolchain
(1.94.1) and Linux prerequisites (`libclang-dev`, `libdbus-1-dev`, `pkg-config`
on Debian). The Cargo package is `fips-mesh`; the binary and example names did
not change. From that checkout on Linux:

```bash
cargo build --release --locked -p fips-mesh --bins --example native-echo --example native-surface
install -m 0755 target/release/{fips,fipsctl,fipstop,fips-gateway} testing/docker/
install -m 0755 target/release/examples/{native-echo,native-surface} testing/docker/
docker build --label org.opencontainers.image.revision="$(git rev-parse HEAD)" \
  -t fips-test:latest testing/docker
```

On macOS, run the Linux build in Docker using a Linux Rust image and the same
dependencies; native macOS binaries cannot run in this image.

## CI and deployments

`.github/workflows/fips-real-daemon.yml` fetches the exact v0.6.0 commit, builds
this image for `linux/amd64`, and runs the mandatory suite for relevant PRs,
on a nightly schedule, or by manual dispatch. Failure diagnostics are retained
for seven days.

Outside the fixture, follow the pinned upstream
[v0.6 migration guide](https://github.com/jmcorgan/fips/blob/adff28a104951e4aa68809ae07cf960a15831183/docs/how-to/upgrade-a-node-to-v0.6.md)
and verify the public key before and after upgrading. The Metiq config's
`fips.control_socket` selects the core control endpoint. For Unix sockets the
adapter defaults to the same path with `-ipv6tun` before the extension (for
example `/run/fips/control-ipv6tun.sock`). Use `fips.ipv6_control_socket` for
an override or a TCP adapter endpoint. Grant the Metiq process access through
the daemon's socket ownership/group, not by changing live socket modes.

## Remote gateway v4

`FIPS_REAL_DAEMON_REQUIRED=1 FIPS_GATEWAY_V4=1 ./testing/fips/real-daemon/run.sh`
uses the same pinned image, isolated relay, fixture identities, and
event-driven sidecar readiness as the interop run. It starts production
`metiqd` in node A's network namespace with a disposable pairing catalog,
then uses the Go client from node B. It checks ordinary loopback WS,
rejects an admitted transport peer without device auth, and exercises a
paired v4 handshake, read RPC, admin scope denial, and presence subscription
across independent gateway connection generations. The hosted
`remote-fips-v4` job loads the image artifact produced by the interop job.
