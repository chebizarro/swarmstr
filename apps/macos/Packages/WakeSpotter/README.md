# WakeSpotter for macOS

A local SwiftPM API over the pinned PocketSphinx 5.0.4 keyword spotter.
`apps/macos/build-app.sh` stages its native library, US English acoustic
model, pronunciation dictionary, and both notices into the app bundle
using [the shared CMake package](../../../linux/subprojects/metiq-wake).
The file paths are bundle-relative; the detector does not download models.
Create a `Spotter` from that package directory and call `detect` with
16 kHz mono PCM16; release it to discard the recognition session.
