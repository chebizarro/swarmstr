# Critique: Metiq Parity Round 3 + Native Platform plan (2026-12-17)

## Context / Scope

- **Plan:** `docs/plans/metiq-parity-native-2026-12-17.md`
- **Baseline:** the generated plan in `prompt-exports/oracle-plan-2026-12-17-214656-deep-plan-metiq-pari-df8c.md` (§"Generated Plan", line 131 onward)
- **Coverage:** export content the plan dropped; seams and contradictions; corrections where the code disagrees; gaps in both documents; and open questions that change the order of work.
- **Spot-checked:**
  - `chat_anthropic.go:200-204` (confirmed)
  - `daemon_cmd.go:216` `Setsid` (confirmed, untagged)
  - `conformance.go:121` (confirmed; it names nonexistent `seatbelt`/`nsjail`/`firecracker`)
  - `update/checker.go:17` (confirmed `metiq-org/metiq`)
  - `ci.yml:75-85` (all builds `CGO_ENABLED=0`; darwin cross-compiled from Linux)
  - no `import "C"` anywhere in the repo
  - `internal/nodeclient` holds only `pending_surface*.go`
  - nostrc `gh-agent-event.h:8-11`

The plan carries nearly all of the export's implementation detail and corrects D4 properly. The problems are mostly at the seams between the native apps and the core, and in the dependency data.

## Findings (ranked)

### 1. The C ABI has no path for node invocation, Nostr signing, or binary payloads — Critical
§6.2 defines exactly six event kinds: `state`, `response`, `gateway_event`, `credential_request`, `error`, `closed`. Three things in the plan cannot be carried by them:

- **Node invocation.** §7.4 puts the node connection owner in Go (`internal/nodeclient`) but makes "native platform adapters" do the capture. That needs:
  - a `node_invoke` callback carrying the invocation ID and deadline,
  - a cancel notification,
  - a completion call,
  - progress reporting.

  None of these exist in the ABI.
- **Nostr signing.** Relay chat (6.4) and NIP-46/NIP-55L (7.5) need sign, NIP-44 encrypt and NIP-44 decrypt round-trips on every gift wrap. `credential_request` returns a secret. It does not delegate an operation.
- **Device signing.** Gateway device signing is called a "context-aware device signer" (6.1). The plan does not say whether the Ed25519 key is read into Go or signed natively.
- **Binary payloads.** Camera clips and screen recordings would cross as "UTF-8 byte spans" of JSON. The "existing artifact contract" is asserted but was never verified.

**Fix:** before 6.2 freezes ABI v1:
- add `delegate_request` kinds (`node_invoke`, `sign`, `nip44`) with completion and cancel calls;
- add a binary/artifact handle path (a file descriptor, a file path, or a streamed upload);
- state the key-custody rule for each key type.

### 2. Neither document defines how the first local client gets trusted — High
Native apps need device pairing (7.3: "no pairing … without consent"). Pairing approval, however, needs an already-authorized operator, and on a fresh install the only operator is the CLI.

Nothing says how a first-run GTK or Swift app on loopback obtains a token. Options include a shared token read from a `0600` state file, a CLI-mediated `metiq pair --local`, or auto-approval for same-UID loopback.

This blocks 7.1, 7.2 and the 8.4 "onboarding" handoff. Add it to 6.1 or 8.1 as an explicit decision.

### 3. Native vault adapters contradict `CGO_ENABLED=0` (the code disproves 4.2/6.2 as written) — High
Index 4.2 is "done" only when there are no shell-outs, and it targets the "Security framework on Darwin". Calling Security.framework from Go needs cgo.

Every daemon and CLI build today is `CGO_ENABLED=0`, and darwin is cross-compiled on Linux (`ci.yml:85`). Section 6.2 also promises "ordinary daemon/CLI builds stay `CGO_ENABLED=0`".

**Correction:**
- **Linux:** use pure-Go Secret Service over D-Bus. This keeps `CGO_ENABLED=0`.
- **Darwin:** choose one of two options.
  - (a) Keep the `security` helper for the headless daemon and do Keychain natively in Swift.
  - (b) Accept cgo darwin daemon builds on macOS runners, and amend 6.2, 0.5 and 8.2 to match.

Option (a) is simpler and matches D2's split of custody.

### 4. The relay-chat client has no owner — High
Section 6.4 lists only daemon-side files (`internal/nostr/runtime/remote_chat.go`, `cmd/metiqd/remote_chat.go`). Yet 7.3 defines a `relay-chat` profile transport.

The client side needs a relay pool, NIP-11/NIP-65 selection, AUTH, EOSE-aware backfill, gift-wrap unwrap, and dedup. Neither document says whether that lives:
- in `pkg/metiqclient` and therefore `libmetiq`, or
- in nostrc (`nostr-gobject` on Linux) plus a separate Swift implementation.

The second choice duplicates protocol logic, which D1 forbids. Assign the client to `pkg/metiqclient`, give it a row in the execution index, and make it depend on finding 1's signer delegation.

### 5. FIPS remote: TLS pinning is probably redundant (a simpler design is named) — Medium-High
Section 6.3 requires WSS with a per-profile pinned TLS key, distributed out of band, plus pin rotation. Yet the plan also says:
- the FIPS sidecar owns link/session encryption (5.3);
- `FIPSTransport` verifies that the IPv6 address is derived deterministically from the npub (§2).

**If FIPS sessions are end-to-end authenticated to the peer npub**, plain WS bound to the verified npub-derived address gives the same guarantee. That design needs no certificate generation, no pin UX and no rotation protocol. Device pairing and scopes stay as they are.

There is also a contradiction: "unencrypted WS only on loopback" would forbid that design. Restate the rule as "loopback or verified FIPS peer address". This depends on Q-A below.

### 6. The execution index, the §8 graph and the phase text disagree — Medium-High
Each of these produces wrong `bd` dependency edges:

- **3.1 depends on 1.3,** but the Phase 3 text says "Local wiring (3.1–3.2) can land independently". The export said the same.
- **1.3 → 1.2 → 1.1 is a false serial chain.** The append/replace output contract does not need opaque replay, yet 2.4, 3.1 and 4.4 all wait on it. Make 1.3 depend on 0.1 only.
- **8.2 depends only on 8.1 and 0.5,** but its done-when includes "desktop packages". It needs 6.2, 7.1 and 7.2, which the graph shows as `P7 ──► P8.2`.
- **2.2 hard-depends on 6.1.** The phase text and the export say "when available". Either split the streaming attach work into its own row or drop the edge.
- **2.1 `update.hold`** is wired to "updater policy", but `metiq update` only prints a curl hint today (`admin_ops_cmd.go:40-65`). Real policy arrives in 8.4. Move `update.hold` to 8.4 or add the edge.
- **3.3 (inbound editor ACP) depends on 4.1.** The phase text gates only outbound 3.4 on containment. Keep the edge only if editor terminal capabilities execute locally.
- **7.1 and 7.2 omit 4.1,** although the Phase 7 text says "Phase 4 vault and policy (4.1–4.2)". Approvals for sandboxed exec need it.
- **6.4 omits 4.2.** Relay identity lives in the vault, and the export's Phase 6 required vaults for every remote lane.
- **IDs `bd` cannot express:** "Q1" (8.3) and "7.1/7.2" (7.4). Make Q1 a decision issue and split 7.4 per platform.
- **Index IDs do not match the section numbers.**
  - Index 7.3 is the node runtime, but section 7.3 is App state.
  - Index 7.4 is Identity, but that is section 7.5.
  - Section 7.3 (profiles, generation fencing, approval reconcile) has no row at all.
- **The §8 graph lacks edges** P6.1→P2.2, P1.3→P4.4, P3.1→P4.4 and P6.1→P6.3.

### 7. nostrc is a build and packaging dependency that no release job produces — Medium
Section 7.1 links `nostr-gobject-1.0`, `nostr-gtk-1.0` and `libnostr` through pkg-config. D5 says the deb and rpm packages "depend on system" libraries, but nostrc is not in distro repositories.

8.2 therefore needs a pinned nostrc build, either vendored as static libraries or shipped as companion packages. Its licences also need attribution. Grotto (the NIP-55L provider) is a runtime dependency that the installer never offers.

D5 should also name the supported distros. GTK 4.14 and libadwaita 1.5 exclude Debian 12 and Ubuntu 22.04.

### 8. Version skew between app and daemon, and the app's update channel — Medium
In 8.4 the CLI and daemon switch "as one generation". The desktop app (DMG, deb or rpm) updates separately, and the macOS app has no updater at all (openclaw uses Sparkle).

Native clients request `[4,4]`, but the plan has no policy for additive-feature skew or for a stale bundled `libmetiq`.

App-first installs also break the plan. For example, a user who installs only the DMG has no CLI, so 7.5's "invoke installed CLI by absolute verified path" fails. "Verified" is also undefined: does it mean a code-signature check, a manifest hash, or an expected prefix?

Decide whether the `.app` and the Linux package bundle `metiq` and `metiqd`, and add a skew test to `installer-e2e`.

### 9. Q2 framing: kinds 1200–1202 are not drop-in rumor kinds (correction) — Medium
Groundhog defines them as plain agent-activity kinds with a 4096-byte JSON cap (`gh-agent-event.h:8-11`). No gift-wrap handling appears in `gh-agent-event*.c`.

Using them as encrypted rumors would change their semantics and would still require Groundhog changes. The cap also constrains `chat_run` snapshots.

Recommend new kinds registered in cascadia-nips, plus an optional Groundhog renderer. Treat 1200–1202 as a possible public-activity projection, not the chat transport.

### 10. App lifecycle and cancellation ownership are unspecified — Medium
The plan does not say:
- whether the node connection and operator subscriptions survive window close (a `GApplication` hold or background portal on Linux; `LSUIElement` on macOS);
- what happens to in-flight node captures and pending approvals when the app quits;
- whether Go-runtime shutdown via `close`/`release` happens before process exit;
- how approvals surface when no client is connected.

Add these to the 7.3 state section with tests. For example: quitting during a capture reports failure to the daemon, and nothing is left orphaned.

### 11. Minor accuracy fixes
- **`conformance.go:121`** also names `nsjail` and `firecracker`. Neither is registered, so 4.1's "only names drivers that exist" fix must cover all three.
- **CI build matrix:** 0.5 should also add `CGO_ENABLED=0 GOOS=darwin` builds of `cmd/metiq` (the CLI). `ci.yml` builds only the darwin daemon.

## Questions that would change the design or order

- **Q-A.** Does FIPS v0.6 give end-to-end, npub-authenticated encryption to an arbitrary TCP port on the peer's address? If yes, drop TLS pinning (finding 5).
- **Q-B.** Must the native apps work when installed alone (DMG or deb only), with an embedded or bundled daemon and CLI? This changes 7.5, 8.2 and 8.4 (finding 8).
- **Q-C.** Which local bootstrap trust model do you accept: a filesystem token, CLI-mediated pairing, or same-UID auto-approval? This blocks 7.x (finding 2).
- **Q-D.** For the darwin vault: keep the `security` helper in the daemon with native Keychain in Swift, or accept cgo daemon builds? (finding 3)
- **Q-E.** Should the relay-chat client live in the shared Go core, so nostrc supplies only UI and signer? (finding 4)
- **Q1 (existing).** Who is the release owner? This gates 8.3 and everything after it.
