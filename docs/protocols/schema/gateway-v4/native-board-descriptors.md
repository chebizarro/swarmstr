# Native board descriptors (W7.3)

To place an installed `plugins.uiDescriptors` entry, call `board.widget.put`
with the board session and widget name, and set `content` to
`{ "kind": "native-descriptor", "descriptorId": "plugin.card" }`. The daemon
resolves the descriptor and derives capabilities from its bindings and action
verbs. Any supplied `declared` field has no effect on a native widget.

`board.get` returns `contentKind: "native-descriptor"` and `nativeDescriptor`
with the plugin ID, descriptor ID, title, description, binding IDs and action
verbs. A granted instance gets an expiring `viewTicket`, `viewGeneration` and
`viewTicketTtlMs`, never a `frameUrl`. Use `board.data.read {ticket,bindingId}`
and `board.action {ticket,action}` for that widget only. The daemon checks the
current widget revision, instance, grant and capability on each use.

`board.widget.grant` is the only approval path. Present the displayed revision
and instance ID after explicit confirmation. A `rejected` decision can also
revoke a granted native instance. Re-putting a native widget does not preserve
a grant; replacing or unloading the pinned package invalidates the ticket.
Re-put the widget to review capabilities from a replacement package. Refresh
the selected board on `board.changed`. Refresh expired tickets with `board.get`,
not by retrying the write.

Scopes are unchanged: read for `board.get` and `board.data.read`, write for
`board.widget.put` and `board.action`, approvals for `board.widget.grant`.
These methods are sensitive on Nostr control ingress. The replay cache does
not retain ticket-bearing reads or binding results. Control ingress retains
event-level write deduplication; native clients do not replay writes.
