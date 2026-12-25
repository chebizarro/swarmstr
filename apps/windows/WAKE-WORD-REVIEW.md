# Wake word component evaluation — W9.12 (swarmstr-5v4ua.64)

## Component choice

Microsoft's [ConversationalAgent voice activation APIs](https://learn.microsoft.com/en-us/uwp/api/windows.applicationmodel.conversationalagent)
are a Limited Access Feature, not a general-purpose third-party wake-word
API. The Windows Speech APIs do not promise local-only recognition for all
locales. Neither is acceptable as the privacy boundary.

Use PocketSphinx 5.0.4 in keyword-only mode, shared with Linux. The runtime
is BSD-style and the pinned US English acoustic model has a separate
BSD-2-Clause notice (~6.2 MiB plus the runtime and two-word dictionary).
We prefer its clear redistribution terms and small CPU-only native C
package over the sherpa-onnx English model's unresolved redistribution
terms. This is not a claim that PocketSphinx is as accurate as neural KWS:
its old acoustic model and one-thread CPU cost need noisy-room and hardware
measurement. Building a new recognizer or extracting undocumented system
code brings more accuracy, maintenance and platform risk. WebView
microphone capture brings unnecessary script/network surface. Native WinUI
controls present the preference and indicator, and the tray tooltip
reports listening status without activating the window. The standalone
package stages the ARM64/x64 DLL, model and notices for MSIX. WTS lock,
logoff and disconnect stop capture; without initial session state or WTS
registration the listener stays off.

## G9 manual false accepts and misses

**NOT RUN** — SSH qualification uses Windows Session 0, not an interactive
user desktop. Run the [quiet/noisy trial](../linux/WAKE-WORD-REVIEW.md#g9-manual-false-accepts-and-misses)
on packaged ARM64 and x64 builds, including Narrator, the tray tooltip,
microphone denial, Win+L and unlock, CPU, and offline operation with a
loopback daemon.
