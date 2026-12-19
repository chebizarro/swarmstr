# Relay outcomes

Metiq's pool uses the same wire parser as its protected NIP-78 connection.
Ordinary pool operations own a socket per relay and operation; they do not call
the pinned `nostr.Relay.Publish` or `Auth`. There is no shared OK callback map
to reset on disconnect. NIP-77 still uses the pinned client for NEG negotiation
only; its ordinary transfers use this transport.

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
