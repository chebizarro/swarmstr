# Wake word component evaluation — W9.12 (swarmstr-5v4ua.64)

## Component choice

GTK and libadwaita supply native preferences and indicators but no system
keyword recognizer. PipeWire/GStreamer provide capture, not detection.
Use the PocketSphinx 5.0.4 CPU keyword search in
[`subprojects/metiq-wake`](subprojects/metiq-wake), not the general
transcription model. The package is BSD-style licensed and its pinned US
English acoustic model carries an explicit Alpha Cephei BSD-2-Clause notice.
The model is 6.2 MiB uncompressed, plus the native library and two-word
dictionary. The 5.0.4 source distribution is pinned by SHA-256. Upstream
maintains CMake builds, but describes its acoustic algorithms as old; expect
less robustness across accents and noise than a modern neural spotter. CPU
and wake-word accuracy on physical hardware are not yet measured. The local
streaming decoder runs on one CPU thread; no accelerator or language network
service is required.

sherpa-onnx Zipformer KWS has a small streaming model and a permissively
licensed runtime, but the English GigaSpeech variant lacks an unambiguous
redistribution notice in the release archive ([upstream discussion](https://github.com/k2-fsa/sherpa-onnx/issues/4235)).
A custom recognizer or extraction offers no accuracy/maintenance advantage
over consuming the native library. The WebView path adds microphone and
script attack surface and is not needed. Native GTK controls remain keyboard
and screen-reader reachable; the listening text does not take focus. The
Linux package installs both notices beside the model and under the desktop
documentation path. Capture fails closed without an active, unlocked
logind session. Desktop compatibility with real LockedHint producers remains
part of the hardware check. Tray display uses W8.3's optional
`ayatana-appindicator-glib >= 2.0.3` (`libayatana-appindicator-glib-dev` on
supported Debian/Ubuntu versions); the Debian 13 CI image does not provide
it. Without a tray watcher, capture is limited to a visible, non-minimized
window.

## G9 manual false accepts and misses

**NOT RUN** — container coverage has no interactive microphone, session lock
or tray. On a desktop with PipeWire and an active logind session, enable the
setting in Preferences. In a quiet room and with moderate conversation or
speaker noise, record 20 attempts each of “Hey Metiq” (misses / attempts) and
ten minutes of unrelated conversation including “hey, metric” (false
activations / minutes). Record accent, device, noise, CPU, and latency.
Verify the tray and in-window indicators, microphone denial, Stop at lock,
and automatic resume after unlock. Repeat with Wi-Fi disabled and a
loopback daemon, and check no audio is sent until a Talk turn.
