# W5.7 qualification probes (not app dependencies)

Results and limitations: [decision record](../../../docs/investigations/native-nostr-library-qualification.md). The harness uses pinned candidate revisions/package versions and the SHA-256-checked public NIP-44 vectors. It deliberately does **not** contain a Nostr implementation or an app adapter. No gateway credentials, Keychain, Windows vault, or configured public relays are involved.

## Selected nostrc fallback (native C diagnostics)

On macOS, run `bash tests/qualification/native-nostr/run-nostrc-macos.sh /path/to/local/nostrc` from this checkout. The local Git object store must contain `00f57699da3ae067924b71dc1e54d30b29580eba`. The runner archives that exact tree into disposable home-directory scratch (no submodules needed for this headless target set), builds Release with CMake/Ninja and uses the host's C dependencies. It reports each stage's exit code and still runs loopback if a vector fails.

The NIP-44 executable is nostrc's own SHA-256-pinned specification suite. Fixed-nonce encryption there exercises its test-only primitive assembly, not a public fixed-nonce API. `metiq-nostrc-vectors` consumes the shared `private_message.json`: exact decrypted bytes, canonical rumor ID, NIP-59 validation/unwrap and direct NIP-17 checks. Experimental chat tags/author constraints are checked by the fixture, not implied by generic `nip59_unwrap`. It prints `PASS`/`FAIL` for every row, including native behavior that disagrees with the shared strict envelope; it does not add app-side validation to turn a mismatch green.

`metiq-nostrc-loopback` runs under `TestNostrcQualificationLoopback` in the existing Go relay-chat interop package. It uses a real local HTTP/WebSocket listener and the Go NIP-46 signer, not fake client transport calls. The relay waits for the backfill/realtime barrier before dropping the first socket, rejects one reconnect upgrade, then requires REQ, deduplicated delivery, EOSE and CLOSE on the replacement socket. The native code waits for protocol transitions, not sleeps; process deadlines fail the test. The signer modes pair and sign over loopback. The additional `bunker-closed` mode requires a pending RPC to surface the terminal subscription reason after a positive publish ACK. The older pin timed out instead; the current pin passes on macOS. None of these modes qualifies external signer compatibility.

On Windows, stage a clean archive of the same pin in a disposable directory, under the required host-side VM lock. Run `build-nostrc-windows.ps1 -Source <archive-root> -Build <scratch-build> -Stage <new-dll-dir>` to build Release ABI 2 with the ARM64 MSYS2 prefix, test the native facade and full NIP-44 specification suite, and list the recursive PE dependency closure. Neither native C probe qualifies Swift or P/Invoke ABI, production key custody, trimming or shipping size/signing. For the P/Invoke shared private-message diagnostics, run `Metiq.Tests` with `-p:MetiqNostrcStage=<absolute-path-to-dll-dir>`; the staged tests cover invite DPAPI storage, strict remote-decryption admission with fixture keys, and the Windows relay-chat adapter on a local AUTH-required relay. They are not an interactive WinUI or external-signer result.

The shared build also produces `metiq-nostrc-facade-signer`. Set `METIQ_NOSTRC_FIXTURE` to its absolute path and run `go test -v -count=1 -run '^TestNostrcQualificationLoopback$/^(bunker|bunker-closed|invite)$' ./apps/linux/src/relaychat/interop`. On Windows place the staged DLLs on the fixture process's PATH. The Go test executable can be cross-built with `GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go test -c ./apps/linux/src/relaychat/interop` and run on the VM with the same filter in `-test.run`. These modes run client calls through the pinned facade; the fixture uses the core library only to verify the returned signature. Use the direct C probe for the `relay` mode; the facade signer probe does not qualify facade relay callbacks or AUTH recovery.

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
