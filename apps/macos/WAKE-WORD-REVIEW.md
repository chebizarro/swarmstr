# Wake word component evaluation — W9.12 (swarmstr-5v4ua.64)

## Component choice

Prefer the system Speech framework (macOS 15+), with locale-specific
`supportsOnDeviceRecognition` checked before each request and
`requiresOnDeviceRecognition` always true. This needs no model bytes in
that path. Apple maintains the framework with the OS. Contextual phrase
biasing is not a dedicated keyword model; recognizer segmentation, locale,
accuracy, and continuous CPU cost need measurement. The app does not use a
server recognizer if on-device availability or permission fails.

For locales for which Apple cannot guarantee on-device recognition, use
the bundled, English-phrase-only PocketSphinx 5.0.4 fallback. It is a
compact CPU keyword search (~6.2 MiB acoustic model, plus the native
library), BSD-style licensed with separate BSD-2-Clause model attribution.
The underlying algorithms are old, so noisy-room or non-US accents may
raise the miss rate. See the [Linux evaluation](../linux/WAKE-WORD-REVIEW.md)
for sherpa-onnx licensing and the maintained-library vs custom/web tradeoff.
The SwiftPM adapter is under `Packages/WakeSpotter`; its CMake dependency
is pinned by SHA-256. Models and notices are staged together in the bundle.
SwiftUI controls and the system MenuBarExtra expose the state without
stealing focus. Screen lock events and session deactivation stop capture.

## G9 manual false accepts and misses

**NOT RUN** — requires a packaged, signed app and an operator at a
microphone. Follow the [quiet/noisy trial](../linux/WAKE-WORD-REVIEW.md#g9-manual-false-accepts-and-misses)
for both an Apple-supported locale and the bundled fallback. Record which
backend was used, both error rates, CPU, latency, permissions and
lock/unlock behaviour. Repeat with network off and a loopback daemon.
