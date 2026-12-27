# W9.13 memory browser — DD8 component evaluation

Bead `swarmstr-5v4ua.65`. This is a composition of existing controls, not a reusable custom widget. There is no manifest exception. This file supplies the evaluation for the issue record; the implementation run is read-only in Beads.

| Platform | Choice | Why |
| --- | --- | --- |
| Linux | GTK stack/switcher, entries, dropdowns, labels and text view; libadwaita destructive alert | Fits the existing Library page and native focus/navigation patterns; the irreversible action has a named target and defaults to Cancel. No nostrc widget is needed for ordinary text and forms. |
| macOS | SwiftUI tab view, native form, pickers, text editor and alert | Fits the existing Library navigation; native text and the platform destructive/cancel alert roles are sufficient. |
| Windows | WinUI Pivot, combo boxes, text controls and ContentDialog | Fits the existing native shell; no WebView2 dependency and Cancel is the dialog default. |

No third-party widget, extraction, custom renderer, web view, or new component package was necessary: platform controls cover filtering, text inspection and editing, and explicit confirmation. Keyboard, screen-reader and interactive appearance claims require manual evidence rather than being inferred from these choices.

The W9.13 row uses independent method grants from the current hello; no guessed minimum daemon version, offline cache, outbox or replay policy is introduced. `memory.record.forget` targets a record version. The alert names that record and warns that forgetting the head removes the lineage and cannot be undone. Session-scoped `memory.forget` is not offered here. `memory.intents.arm` and `.cancel` are the standing-intent operations; there is no standing-intent enumeration method in this contract. Recent order, history, graph reads, pinning and replication pairing remain separate rows.
