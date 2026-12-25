# Desktop setup process handoff (v1)

Launch the verified foreground daemon with absolute `--bootstrap` and
`--config` paths and `--desktop-handoff=R,W`. Do not pass gateway overrides
or supervisor flags to this process. This is not an attach or token-reset API:
an already running or configured instance is never adopted.

Create two private anonymous pipes and inherit only the child's two ends:
`R` is the **read** end of the lifetime pipe and `W` is the **write** end
of the frame pipe. On POSIX these are decimal child file descriptors; on
Windows these are decimal HANDLE values in the explicit inheritance list.
Close the parent's copies of the child ends after spawning. Never write to
the lifetime pipe. Hold its write end until shutdown is desired; EOF asks
the daemon to cancel normally. Wait for child exit before starting a service.

On Windows the setup directories must be on a local fixed drive without
reparse-point components, owned by the interactive user, with an owner-only
DACL inherited by files and directories. The daemon can create the immediate
directories when absent. Existing bootstrap/config/onboarding and lock files
must also be owner-only. Do not place them in a shared directory.

Read LF-terminated JSON objects, each at most 512 bytes including LF.
Treat unrecognized versions, invalid frames and premature EOF as failure.
Never log or persist a frame containing a setup token.

1. `{"version":1,"type":"setup","endpoint":"ws://127.0.0.1:PORT/ws","setupToken":"…"}`.
   Use the token for both connect bearer authentication and `setup_token`
   in setup RPCs. Read `setup.detect` to resume the durable phase.
2. After receiving successful `setup.activate`, wait for
   `{"version":1,"type":"gateway","endpoint":"ws://127.0.0.1:PORT/ws"}`.
   This is a different listener. Pair using the committed bootstrap and
   authenticate the paired credential before proceeding.

A terminal `{"version":1,"type":"failure","code":"…"}` can replace either
frame. Codes are `startup_failed`, `state_unavailable`, `already_configured`
and `gateway_unavailable`. If activation was committed, a startup failure
does not roll it back. Frame-pipe EOF after the gateway frame is normal;
only the lifetime pipe controls the daemon's continued ownership.

## Desktop resume after sealing

`setup.detect` is authoritative only before sealing. The verified desktop
CLI helper writes an atomic activation marker under the app's local metadata
before sending `setup.activate`. It contains the state directory, the public
identity, the live-verified revision, and a random binding ID. It contains no
token. A sealed bootstrap with no matching marker is offered for ordinary
pairing only; it is not adopted for supervision.

When the original foreground child is gone, the helper can start another
owned foreground child with the private pipe and `--desktop-resume=PUBKEY`.
The daemon requires the same sealed identity under the state lock. This mode
never opens the setup listener or rotates a verifier; it emits only a normal
gateway or failure frame. The helper does not send the bootstrap bearer to a
listener that cannot prove it is the handoff child. It uses the existing
loopback, signed-device `device.pair.code` permission and redeems the code with
that same device key. No new RPC is exposed.

The app vault persists the returned device credential; the wizard confirms it
by authenticating, closes the private lease, and waits for process exit before
supervisor operations. Status reconciliation and a second device-token
authentication after start complete the service phase. Supervisor errors do
not undo the setup transaction.

## Attended provider verification

Before requesting a live check, tell the user it sends a small synthetic
completion to the configured provider(s) and may incur charges. Send
`setup.verify` with `providerCheck: "live"` only on consent. It sends no
history, user prompt, system prompt, or tools. There is no fallback or retry.

Require `ready: true` and `providerCheck.status: "passed"` on the current
prepared revision before requesting activation. The check has its own
`revision`; `setup.detect` returns the stored result (if any) for the
current preparation. Changing the preparation invalidates it. An adapter
without a bounded one-shot completion reports `unsupported`. CLI requests
without `providerCheck` retain the legacy presence check. Closing the setup
connection cancels a pending verification; do not expect a response on the
closed socket.
