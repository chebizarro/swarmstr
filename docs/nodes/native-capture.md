# Native still capture

Native node hosts opt in by supplying an adapter to the node runtime, allowlisting its command, and providing a local per-invocation consent policy. The daemon must also approve the command for the paired node. Neither the desktop apps nor the synthetic conformance runners enable real capture automatically.

| Platform | Command | Adapter and availability |
| --- | --- | --- |
| macOS 15+ | `screen.capture` | `MacCaptureAdapter.screen`: ScreenCaptureKit still of the main display; requires Screen Recording permission and a shareable main display. |
| macOS 15+ | `camera.snap` | `MacCaptureAdapter.camera`: AVFoundation still from the default video device; requires camera authorization and a usable device. A host requesting system authorization needs `NSCameraUsageDescription`. |
| Linux | `screen.capture` | `metiq_node_portal_screenshot_adapter`: requires a session bus and Screenshot portal v2+. Requires local runtime consent and requests an interactive portal screenshot. Reconnect to refresh advertisement after permissions or backend availability change. |
| Linux | `camera.snap` | `metiq_node_portal_camera_adapter`: requires the Camera portal, a reported camera, and a reachable PipeWire server. After `AccessCamera` is granted, takes one frame from a camera on the portal-authorized remote. |
| Linux | `screen.capture` | `metiq_node_portal_screencast_adapter`: requires the ScreenCast portal with monitor or window sharing and a reachable PipeWire server. Takes one frame from the source selected in the portal and closes the session. |

These adapters take empty arguments and stage a bounded JPEG. Linux stills have a longest edge of at most 1280 pixels and a 512 KiB limit. The PipeWire adapters are built only when Meson finds `libpipewire-0.3` (>= 0.3.44); their declarations are in `metiq-portal-capture.h`. Opt in by probing off the UI thread and registering only successful adapters. Choose **one** `screen.capture` adapter: ScreenCast or interactive Screenshot. Probes do not request permission; portal authorization and actual frame negotiation happen at invocation time. Reprobe before reconnecting to refresh advertised capabilities.

There is no device-selection API, screen recording, or continuous streaming. The PipeWire reader requires a supported CPU-readable raw video format (packed RGB/BGR or YUY2); it does not import GPU-only buffers or decode compressed camera video.

## Invocation retries

The daemon records a native invocation ID before sending the capture request and saves its terminal result before acknowledging it. A matching retry (same paired credential, node, command, arguments and timeout) returns the stored result without dispatching again, even after restarting the daemon and node. A reserved ID with an unknown outcome is returned as an error rather than retried. This does not recover a capture lost before the terminal result was stored. IDs are retained for 24 hours beyond the invocation deadline, with a ceiling of 1,000 invocations and a 16 MiB ledger. Use a new ID for a new capture. This guarantee is for native invokes dispatched through the daemon, not replays injected directly into a node connection.

## On-device QA (not covered by fixtures)

- macOS: test signed hosts with Screen Recording and Camera allowed, denied and revoked; verify capture of the main display and default camera, and verify no advertisement at reconnect when permission, display or camera is missing. Check cancellation during capture and that the camera indicator clears.
- Linux Screenshot: test interactive approval, denial and cancellation on GNOME and KDE Wayland, and check the portal-owned file lifecycle on each backend.
- Linux Camera: on GNOME and KDE Wayland with a physical camera, verify local consent and portal approval/denial, cancellation during the prompt and frame wait, camera indicator clearing, and no `camera.snap` at reconnect after unplugging the camera. Check a valid JPEG within the size limit.
- Linux ScreenCast: on both Wayland backends, select a monitor and a window in separate invocations; verify the JPEG shows only the chosen source. Deny/cancel the chooser, cancel while waiting for a frame, and stop sharing from the desktop indicator. Check that no artifact is produced for cancelled invocations and that the sharing indicator/session clears.
- Linux availability: verify opt-out and failed local/daemon consent never open a portal; test missing portal support and a stopped PipeWire server at probe time. Check a build without PipeWire still offers only the Screenshot screen adapter when opted in.
- Both: with a private gateway and real adapters, restart both ends after a successful capture, retry the same invocation ID, and confirm the original artifact ID and no new capture. Restart during an invocation and confirm the unknown-outcome error does not cause recapture.
