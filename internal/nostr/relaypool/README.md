# Relay outcomes

Metiq's pool uses the same wire parser as its protected NIP-78 connection.
Each pool shares one socket per normalized relay URL across ordinary REQs and
publishes. A single reader routes subscription frames by subscription ID and OKs
by event ID. Disconnect resolves and clears pending OKs under the same mutex as
the reader; the pinned `nostr.Relay.Publish` and `Auth` are not used. NIP-77 still
uses the pinned client for NEG negotiation only.

After a disconnect, a shared dial attempt uses capped, jittered exponential
backoff. Live subscriptions re-REQ with their own last delivered timestamp minus
a two-second overlap, bounded below by the original `since`; event IDs suppress
replayed events. In-flight publishes fail rather than being resent ambiguously.
Sockets with no active operations are retained for one minute for reuse.
`Pool.Close` cancels connection IO and waits for its workers. The reader never
waits for a subscription consumer. A full mailbox retires only that subscription
ID and queues its CLOSE without blocking the reader. After draining queued
frames, a live consumer reissues its REQ on the same socket and a fetch reports
`ErrSubscriptionOverflow`. Before EOSE, a reissued REQ keeps the existing filter
so a partial newest-first backfill cannot skip older events.

- `auth-required:`: sign the challenge for that relay on the same connection,
  wait for the matching positive AUTH OK, and reissue the operation once.
  Protected NIP-78 still requires AUTH OK *before* any application frame.
- `rate-limited:`: retry the rejected operation after 1, 2, and 4 seconds,
  bounded by cancellation and the retry budget. Intermediate refusals are logged.
- `restricted:`, `error:`, other prefixes, and unprefixed refusals: no
  protocol-level replay; log and return the rejection as received.
- An accepted OK remains accepted even when its message has a prefix such as
  `duplicate:`. The final OK text is carried separately from the outcome.

The CLOSED-aware stream APIs preserve the reason and optional fourth field.
Consume both channels (or cancel the context). `Backfill` and `FetchRelay`
provide error-returning reads. Compatibility streams that return only events
or events plus EOSE log failures; they cannot convey a separate terminal reason
to their own callers. Application-level policies may still aggregate outcomes
or choose success when another relay accepted.
