# W5.7 qualification probes (not app dependencies)

Results and limitations: [decision record](../../../docs/investigations/native-nostr-library-qualification.md). The harness uses pinned candidate revisions/package versions and the SHA-256-checked public NIP-44 vectors. It deliberately does **not** contain a Nostr implementation, an app adapter, or invented replacements for the missing shared byte-parity vectors. No gateway credentials, Keychain, Windows vault, or configured public relays are involved.

## macOS

From the repo root, with Swift 6.4 and Xcode selected:

```sh
bash tests/qualification/native-nostr/run-macos.sh swift-nostr
bash tests/qualification/native-nostr/run-macos.sh swift-nostr-pinned
bash tests/qualification/native-nostr/run-macos.sh nostr-sdk-ios
bash tests/qualification/native-nostr/run-macos.sh rust
bash tests/qualification/native-nostr/run-macos.sh relay
```

`swift-nostr` observes default resolution; `swift-nostr-pinned` applies a diagnostic secp256k1 pin and uses the candidate's own upstream suites. The `nostr-sdk-ios` suite is also upstream. `rust` checks the public API of the published Swift FFI product from a Swift 6 consumer. The pin is not an app dependency or a promise the rest of the transitive graph never changes. SwiftPM dependencies and compilation artifacts are scoped to a disposable scratch directory and removed on exit. The Rust XCFramework download is about 233 MB per clean invocation.

`relay` uses a real in-process rust-nostr relay server (in-memory database, loopback listener) with both read and write authorization enabled. Its client is the pinned `swift-nostr` package; it does not test the Rust client. An async responder barrier waits for two explicit auth denials before returning the auth event; observe accepted AUTH, accepted republish, verified EVENT, and EOSE after automatic re-REQ. The 45-second process watchdog is a failure bound only. This does not test either NIP-46 pairing direction.

## Windows

On the authorized test VM, copy `Probe.csproj`, `Program.cs` and `run-windows.ps1` into a dedicated disposable staging directory. In that directory also stage the [public vector file at the pinned revision](https://raw.githubusercontent.com/paulmillr/nip44/671a1f04bcfacaf125b0db68adc45bc9ce0e763b/nip44.vectors.json) as `nip44.vectors.json`; the vector probes verify its SHA-256 before use. Run the script with .NET SDK 9.0.321, using `-Stage <path>` if supplying its body via PowerShell `-EncodedCommand`. To run a single candidate, pass `-Candidates NNOSTR`, `RUST`, or `MARFUSIOS`. The script publishes one candidate/RID at a time, with a private NuGet/CLI scratch directory and no reusable build servers. Run it in a fresh PowerShell process; it sets process environment variables. Once done, remove the dedicated staging directory too.

Both Windows RIDs execute; on ARM64 Windows the x64 result is emulated. The printed bytes reflect a trimmed console probe, **not** an app MSIX. A successful smoke does not qualify a candidate's whole assembly for trimming. On both platforms the Rust public API probe intentionally fails the pinned JSON's legacy oversized-input rejection checks; see the decision record for the newer protocol's extended prefix. A green run of a probe or fixture suite is not an all-criteria qualification.
