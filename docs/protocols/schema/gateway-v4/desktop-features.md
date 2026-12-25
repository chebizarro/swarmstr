# Generating the v4 desktop feature tables

From the repository root:

```sh
go run ./internal/gateway/protocol/contract/cmd/desktop-features
go test ./internal/gateway/protocol/contract -run '^TestDesktopFeatureRegistryMatchesDescriptors$'
```

The generator writes the [feature matrix](desktop-feature-matrix.md), the Linux
header under `apps/linux/src/client`, the Swift tables in `MetiqKit`, and
`apps/windows/Metiq.App/Gateway/DesktopFeatures.g.cs` for W5.3. The Go client
conformance CI lane runs the registry test and compares all four files byte for
byte. Commit the generated files with any source changes.

## Reading the tables

- Route, feature, method and event identifiers are stable strings, not ordinal
  values. The feature's method and event lists are **all required**, and a
  platform exception disables only the named platform. Protocol 4 and an allowed
  build alone are not sufficient: require advertisement on the current socket
  and the effective grant. A server denial always overrides client preflight.
- `operator` means an authenticated operator whose grant satisfies every
  descriptor scope in `allScopes`. Use the gateway's implications: `operator.write`
  satisfies `operator.read`; read and write both satisfy `operator.sessions.read`.
  Admin is not a substitute for unrelated scopes. `setup` uses the private setup
  listener, `separate-transport` is not a gateway grant, and `local` has no RPC
  predicate. A method descriptor is not proof of resource or event visibility.
- `baseline` uses W1.1's captured prior release `v0.1.0-alpha.11` for existing
  online behavior; this is not the first qualified desktop release. The registry
  tests require successful envelopes for baseline RPCs in both W1.1 builds.
  `qualified` is reserved for a later verified build. `planned` and `unqualified`
  have a **null** minimum build (an unsatisfiable gate, not an unbounded range).
  Planned registrations stay blocked even if a sibling row lands the handler.
  `local` describes client-owned functionality, with no daemon build required;
  it does not claim the UI or OS integration is implemented.
- Offline modes describe the intended behavior once separately qualified, not
  permission to persist data: `online` forbids queued writes, `snapshot` is a
  read-only saved projection, `pending-edit` needs explicit review on reconnect,
  and `outbox` is exclusive to receipted local turns. Cache-policy decisions,
  namespace isolation, and reconnect review still apply.
- Request definitions and required-params bits come from the curated v4
  `Request` rules. Event payload definitions come from `Event`; result bindings
  are explicit in the manifest because responses carry only a request ID.
  Tables include the referenced `$defs` closure. A missing definition means there
  is **no curated payload validator** for that binding, not that any payload is
  valid. Do not infer required fields or successful DTOs from capture examples.
  W1.1's README records evidence and known gaps. The connect handshake is
  transport-level and not part of the dispatchable method table.

To add a feature, reference registered WebSocket methods and push events, or
explicitly list planned names and keep the feature blocked. Promote only when
its daemon contract and build are qualified; registration is not qualification.
The optional WhatsApp method catalog is derived from its adapter, but its
feature remains blocked pending positive evidence. W9.1 adds the `workspace`
route and phase-9 contracts here rather than adding generator branches.
