# W10.4 — Desktop memory sync component evaluation

Beads: `swarmstr-5v4ua.70`. This is the evaluation to attach to the issue;
the implementation task does not have permission to write to Beads.

| Platform | Controls and QR choice | Rationale and limits |
| --- | --- | --- |
| Linux | GTK 4/libadwaita controls and native file chooser; reuse the existing libqrencode renderer (LGPL-2.1-or-later); GdkPixbuf and ZBar for still-image decoding (ZBar LGPL-2.1-or-later, distribution packages). | GTK has no QR codec. Reuse the existing renderer rather than embedding a browser or creating a new QR widget. Use a QR-only decoder and accept one code from a local image; paste is also available. |
| macOS | SwiftUI form, SecureField and file importer; Core Image QR generation and Vision QR detection. | The SDK provides both codecs and native image input, avoiding downloads or another package. The importer accepts an image with one matching QR code; paste is also available. |
| Windows | WinUI controls and Windows file picker/imaging APIs; reuse QRCoder 1.7.0 (MIT) for PNG generation; ZXing.Net 0.16.11 (Apache-2.0) for QR-only decoding from native image pixels. | WinUI image controls do not decode QR; Windows point-of-service scanner APIs need scanner hardware and do not cover image import or QR generation. No new renderer or web runtime. |

The controls have accessible names or text labels, native focus and password
entry, and selectable invitation text as a nonvisual equivalent of the QR.
The two inputs are local image and paste, including on the camera-less VMs;
direct camera capture is not implemented. The QR libraries perform image
encoding/decoding only. Approval links leave the app via the platform launcher
after HTTP(S) validation. No web view, new standalone component, exposed
gateway credentials, desktop signer, or platform exception is introduced.
