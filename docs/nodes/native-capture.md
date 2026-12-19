# Native still capture

Native node hosts opt in by supplying an adapter to the node runtime, allowlisting its command, and providing a local per-invocation consent policy. The daemon must also approve the command for the paired node. Neither the desktop apps nor the synthetic conformance runners enable real capture automatically.

| Platform | Command | Adapter and availability |
| --- | --- | --- |
| macOS 15+ | `screen.capture` | `MacCaptureAdapter.screen`: ScreenCaptureKit still of the main display; requires Screen Recording permission and a shareable main display. |
| macOS 15+ | `camera.snap` | `MacCaptureAdapter.camera`: AVFoundation still from the default video device; requires camera authorization and a usable device. A host requesting system authorization needs `NSCameraUsageDescription`. |
| Linux | `screen.capture` | `metiq_node_portal_screenshot_adapter`: requires a session bus and Screenshot portal v2+. Requires local runtime consent and requests an interactive portal screenshot. Reconnect to refresh advertisement after permissions or backend availability change. |

These adapters take empty arguments and stage a bounded JPEG. They don't implement camera enumeration, device selection, screen recording, or continuous streaming. Linux Camera portal/PipeWire and ScreenCast remain unimplemented; no capability is advertised for them.

## Invocation retries

The daemon records a native invocation ID before sending the capture request and saves its terminal result before acknowledging it. A matching retry (same paired credential, node, command, arguments and timeout) returns the stored result without dispatching again, even after restarting the daemon and node. A reserved ID with an unknown outcome is returned as an error rather than retried. This does not recover a capture lost before the terminal result was stored. IDs are retained for 24 hours beyond the invocation deadline, with a ceiling of 1,000 invocations and a 16 MiB ledger. Use a new ID for a new capture. This guarantee is for native invokes dispatched through the daemon, not replays injected directly into a node connection.

## On-device QA (not covered by fixtures)

- macOS: test signed hosts with Screen Recording and Camera allowed, denied and revoked; verify capture of the main display and default camera, and verify no advertisement at reconnect when permission, display or camera is missing. Check cancellation during capture and that the camera indicator clears.
- Linux: test GNOME and KDE portal backends in real Wayland sessions; verify interactive approval, denial and cancellation, no advertisement without a compatible portal, and an uploaded JPEG below the artifact limit. Check portal-owned screenshot file lifecycle on each backend.
- Both: with a private gateway and real adapters, restart both ends after a successful capture, retry the same invocation ID, and confirm the original artifact ID and no new capture. Restart during an invocation and confirm the unknown-outcome error does not cause recapture.
