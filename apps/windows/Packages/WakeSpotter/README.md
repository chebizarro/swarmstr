# WakeSpotter for WinUI

In a Developer PowerShell with CMake and the Windows SDK, run
`powershell -ExecutionPolicy Bypass -File apps/windows/Packages/WakeSpotter/build.ps1 -Architecture ARM64`
(or x64). The staged package contains the pinned PocketSphinx DLL, US English
acoustic model, a two-word dictionary, and LICENSE / MODEL-LICENSE from
[`metiq-wake`](../../../linux/subprojects/metiq-wake). The app copies the
staged package unchanged into its output and MSIX. Never ship the DLL
without the accompanying model and notices. Builds without the package can
use push-to-talk but do not offer local wake detection.

The API is memory-only: construct `Spotter`, call `Detect` with 16 kHz
little-endian PCM16 mono audio, and dispose on match, lock, or capture stop.
