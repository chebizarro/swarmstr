# Metiq desktop links

The external grammar is `metiq://open?profile=<profile-UUID>&section=<route>`,
with optional `&session=<session-key>` only for `chat`. Field order is
irrelevant. The section identifiers are from the generated desktop contract.
For links, the session selector is at most 512 ASCII characters. Use a simple
ID (letters, digits, underscores and hyphens) or a namespaced
`agent:<id>:<id>[:<id>...]` key. Namespaced components may contain periods
after the first character. Secret-key prefixes `nsec1` and `ncryptsec1` are rejected.
Not every valid gateway session key is representable in an external link.

Accept at most 2048 ASCII bytes before decoding, with no fragment, userinfo,
port, path, whitespace or empty/duplicate/extra fields. Split before
percent-decoding keys and values exactly once. Do not interpret plus as space.
Allowlist fields and decoded values; do not log the raw link. Only a stored
profile UUID is accepted, never a URL, token, device credential, or RPC name.

A link is a navigation request, not evidence of current authorization. Wait
for profile loading, the live grant for that section, and (for a session) the
live authorized sessions projection. Do not fall back to a cached session list
or manufacture a session ID. Invalid, unknown and denied destinations use the
neutral shell. The link never pairs or asks to write; contexts started solely
for navigation do not automatically drain an outbox.

All three clients consume [the same parser vectors](desktop-link-vectors.tsv).
