# Meeting transcript archive

A source provider owns capture/import, not gateway authorization or storage.
Its import operation emits completed meeting snapshots to an archive sink.
The initial provider ports OpenClaw's manual speaker-line importer; its input
is a local directory, scanned only on explicit daemon startup with
`--transcripts-import-dir /absolute/path`. Publish completed files by rename
into that directory before startup. Each JSON file contains `meetingId`
(letters, digits, dots, underscores or hyphens), `startedAt` (RFC3339), `text`
(one utterance per line, optionally prefixed with `Speaker: `), and optional
`title`, `accountId`, `agentId`, and OpenClaw-shaped `summary`.

The daemon state lock serializes writers. The private archive under
`daemonservice.StateDir(home)/meeting-transcripts` stores immutable snapshots
by selector (provider/meeting-id/UTC start time); list filters locate meetings
by provider, account, agent and time range. Imports are atomic per meeting and
idempotent; conflicting reimports fail startup rather than replacing history.
Removing input files does not delete the archive. No transcript content comes
from chat or goes to a relay.

The WebSocket gateway uses the normal paired/operator read policy; account
and agent filters are not security boundaries. Startup configuration fixes
advertisement for the life of the gateway. There are no transcript push
events, live meeting capture, or generated summaries; supplied notes are
preserved. Cursors and selectors are opaque to clients, not portable across
daemon implementations. No automatic retention or deletion is performed.
