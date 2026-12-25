# W5.7 qualification probes (not app dependencies)

Results and limitations: [decision record](../../../docs/investigations/native-nostr-library-qualification.md). The harness uses pinned candidate revisions/package versions and the SHA-256-checked public NIP-44 vectors. It deliberately does **not** contain a Nostr implementation or an app adapter. No gateway credentials, Keychain, Windows vault, or configured public relays are involved.

## Selected nostrc fallback (native C diagnostics)

On macOS, run `bash tests/qualification/native-nostr/run-nostrc-macos.sh /path/to/local/nostrc` from this checkout. The local Git object store must contain `e56af6891c4337e0f78ed6327a5d5f6afefbe2de`. The runner archives that exact tree into disposable home-directory scratch (no submodules needed for this headless target set), builds Release with CMake/Ninja and uses the host's C dependencies. It reports each stage's exit code and still runs loopback if a vector fails.

The NIP-44 executable is nostrc's own SHA-256-pinned specification suite. Fixed-nonce encryption there exercises its test-only primitive assembly, not a public fixed-nonce API. `metiq-nostrc-vectors` consumes the shared `private_message.json`: exact decrypted bytes, canonical rumor ID, NIP-59 validation/unwrap and direct NIP-17 checks. Experimental chat tags/author constraints are checked by the fixture, not implied by generic `nip59_unwrap`. It prints `PASS`/`FAIL` for every row, including native behavior that disagrees with the shared strict envelope; it does not add app-side validation to turn a mismatch green.

`metiq-nostrc-loopback` runs under `TestNostrcQualificationLoopback` in the existing Go relay-chat interop package. It uses a real local HTTP/WebSocket listener and the Go NIP-46 signer, not fake client transport calls. The relay waits for the backfill/realtime barrier before dropping the first socket, rejects one reconnect upgrade, then requires REQ, deduplicated delivery, EOSE and CLOSE on the replacement socket. The native code waits for protocol transitions, not sleeps; process deadlines fail the test. The signer modes pair and sign over loopback. The additional `bunker-closed` mode requires a pending RPC to surface the terminal subscription reason after a positive publish ACK. The pin times out instead; the probe remains red for this case. None of these modes qualifies external signer compatibility.

On the Windows ARM64 VM, stage a clean archive of the same nostrc pin and these `nostrc-*` probe files under a disposable directory, using the required host-side VM lock. Use the [unmodified headless DLL build flags](../../../docs/investigations/windows-nostrc-abi-w5-9.md#windows-arm64-evidence), adding `-DCMAKE_PROJECT_INCLUDE=<absolute path to nostrc-probe.cmake>` to configure, then build `test_nip44_vectors metiq-nostrc-vectors metiq-nostrc-loopback nip11 nip42`. Do not inject linker flags to mask missing target dependencies. Once the link gate passes, put the build's native DLL directories and MSYS prefix on the subprocess PATH, run the two vector executables (pass the shared JSON path to `metiq-nostrc-vectors`), and set `METIQ_NOSTRC_FIXTURE` to the absolute `metiq-nostrc-loopback.exe` path before running the Go test. A C probe, on either host, does not qualify Swift or P/Invoke ABI, production key custody, trimming, or shipping artifact size/signing.

## macOS shortlist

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
