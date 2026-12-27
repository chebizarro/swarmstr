# W5.9 — Windows nostrc fallback qualification

`swarmstr-5v4ua.30`: Windows now requires exactly [nostrc facade ABI 2](native-nostr-library-qualification.md#current-pin-facade-abi-2). The original link diagnosis and ABI 1 results below are historical. ABI 2 supplies the missing invite export/import and the two verification stages for NIP-46 decrypted gift-wrap plaintext.

The app saves pending and completed invites under current-user DPAPI in the signer vault, separately from both bunker bindings and gateway credentials. Forget deletes both local signer slots. The experimental native relay-chat pane is compiled only with `MetiqExperimentalRelayChat=true` for an unpackaged app. It uses the existing WinUI controls (DD8: no WebView, reusable widget or manifest exception). NIP-11 eligibility, EOSE-complete NIP-65 discovery and challenge-bound AUTH precede chat; each reconnect has a new socket and AUTH acceptance, and a previous publication is never replayed. No gateway RPC, bearer or outbox crosses the adapter. The shipping manifest stays unqualified.

**Windows 11 ARM64 qualification, 2026-12-27.** The MSYS2 CLANGARM64 Release facade, PE dependency checks and native NIP-44 vectors passed (exit 0; staged unsigned DLL closure: 16,679,936 bytes). On desktop base `5ff8f90e`, the staged .NET solution passed all 280 tests and the unpackaged experimental app built (exit 0 each). After rebasing to `c24bf21d`, the app build still passed (exit 0); the full suite exited 1 (279 passed) when the unchanged `LifecycleTests.PaletteDestinationsNeverWrite` test expired in fake daemon teardown. No Nostr test failed in that run. The separate live native facade probe passed `bunker://`, `nostrconnect://` and terminal signer CLOSED on loopback (exit 0). Managed fixtures cover the nine shared envelopes, DPAPI tamper rejection, correlated negative AUTH, and reauthentication after a WebSocket drop without replaying a rejected publication.

The separate `schtasks /IT` WinUI run (exit 0) used a fresh profile directory and an isolated loopback Go signer and relay. The app paired by `nostrconnect://`, reopened the binding after quit/relaunch, exchanged encrypted chat, then completed another exchange after the relay dropped the socket and acknowledged a fresh AUTH. Forget removed the persisted invite. The scheduled task and VM scratch were deleted. Images: `windows-paired.png`, `windows-restored.png`, `windows-relay-chat.png`, and `windows-auth-recovery.png` under `/tmp/swarmstr-beads/w59/`. This is loopback interoperability and actual WinUI evidence, not external signer compatibility, NIC failure injection, x64, signed package sizes or shipping approval.

**Historical ABI 1 evidence.** The signer settings use WinUI `Expander`, `PasswordBox`, `TextBox` and `Button` controls (DD8: platform controls, no new widget, web component, credential bridge or manifest exception). The controls and vault take no gateway connection, bearer, outbox or daemon context. ABI 1 cannot provide a restartable invite binding or a readiness barrier for displaying the invite. For an opted-in relay-chat adapter, it also lacks standalone signed-seal verification and canonical rumor verification after `nf_signer_nip44_decrypt`. NIP-17 local-key unwrap is not an alternative to remote custody or the kind-1450/1451 chat wire. Do not enable the feature using those primitives as a substitute. The Windows ARM64 solution tests (including DPAPI and the staged facade vectors) and the staged app build both exited 0. Native pairing evidence is separate from WinUI evidence. The interactive signer settings smoke and screenshot were not run: the shared VM account already has Metiq state and the normal app startup can auto-connect a saved profile. No interactive task was created. The historical results that follow are not results from the new Windows app.

## Windows ARM64 evidence

Tested an unmodified `git archive` of nostrc `e56af6891c4337e0f78ed6327a5d5f6afefbe2de` on Windows 11 build `10.0.26300.10251` using MSYS2 CLANGARM64 (`aarch64-w64-windows-gnu`, Clang 23.1.5), CMake 4.5.0 and Ninja. The existing toolchain supplied OpenSSL 4.1.0, libsecp256k1 0.8.1, libwebsockets 4.5.8-unknown, curl 8.23.0, Jansson 2.15.1 and a CMake-discoverable nsync import library. These are diagnostic dependencies, not a reviewed release lock.

With `C:\msys64\clangarm64\bin` on PATH, the headless configure/build was:

```powershell
cmake -S . -B build -G Ninja -DCMAKE_C_COMPILER=clang -DCMAKE_CXX_COMPILER=clang++ `
  -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=ON `
  -DWITH_NOSTRDB=OFF -DLIBNOSTR_WITH_NOSTRDB=OFF -DENABLE_NIP57=OFF `
  -DBUILD_TESTING=OFF -DBUILD_TESTING_FRAMEWORK=OFF -DLIBNOSTR_BUILD_TESTS=OFF `
  -DSIGNET_ENABLE=OFF -DBUILD_RELAYD=OFF -DBUILD_FIPS=OFF -DBUILD_APPS=OFF `
  -DBUILD_LIBHANAMI=OFF -DBUILD_NOSTR_GOBJECT=OFF -DBUILD_LIBMARMOT=OFF `
  -DBUILD_MARMOT_GOBJECT=OFF -DBUILD_NOSTR_GTK=OFF -DBUILD_LIBBLOSSOM=OFF `
  -DBUILD_LIBPORTHOME=OFF -DBUILD_LIBVAULT=OFF -DBUILD_LIBVAULT_MARMOT=OFF `
  -DENABLE_BUD02=OFF -DNOSTR_WITH_GLIB=OFF -DENABLE_NIP42=ON
cmake --build build --parallel 2 --target nostr nip11 nip42 nostr_nip44_core nostr_nip46_core nip59 nip17
```

| Probe | Exit | Observation |
| --- | --- | --- |
| Only `WITH_NOSTRDB=OFF` | configure 0, build 1 | `libnostr/src/store/nostrdb/ndb_backend.c` still compiled and could not find `nostrdb.h`; the source archive does not contain submodules. |
| Also `LIBNOSTR_WITH_NOSTRDB=OFF`, with NIP-57 still enabled | configure 1 | `nips/nip57/CMakeLists.txt` requires nostrdb for BOLT11. |
| Headless command above | configure 0, build 1 | `libnostr.dll` has unresolved imported `inet_pton` and `inet_ntop` from `connection_admit_address`; its link line is missing Winsock (`ws2_32`). |
| Configure with diagnostic `-DCMAKE_C_STANDARD_LIBRARIES=-lws2_32` | configure 0, build 1 | `libnostr.dll` links, but `libnip42.dll` has unresolved `curl_url`, `curl_url_set`, `curl_url_get`, `curl_url_cleanup` and `curl_free` from `relay_url_matches`. `nips/nip42/CMakeLists.txt` links `nostr`, not `CURL::libcurl`. |
| Configure with diagnostic `"-DCMAKE_C_STANDARD_LIBRARIES=-lws2_32 -lcurl"` | configure 0, build 0 | All listed targets build. `llvm-readobj --file-headers` exits 0 and reports `IMAGE_FILE_MACHINE_ARM64 (0xAA64)` for `libnostr.dll`, `libnip42.dll` and all four NIP-46 archive members. |
| `cmake --build build --parallel 2 --target test_nip46_client_connect`, then `build/nips/nip46/test_nip46_client_connect.exe` with build `libnostr`, `libgo`, `libjson` directories added to PATH | build 0, run 0 | Native C consumer linked, loaded and parsed both URI forms. It did not talk to a relay or signer; this is not pairing, reconnect or AUTH evidence. |

## Blocking boundary and handoff

Fix the link dependencies on the owning targets upstream (`nostr` → Winsock on Windows, `nip42` → libcurl). The global linker injection above only isolates those omissions; do not ship it as a substitute for target dependencies. No x64 build was attempted: the VM has no populated x64 MSYS2 compiler/dependency prefix, and ARM64 produced no qualified facade to test in emulation. The upstream Grotto x64 installer workflow is not a WinUI binding test.

The minimum binding closure is `nostr` (event validation, relay/subscription lifecycle and AUTH), `libgo`, `nostr_json`, NIP-11 discovery, NIP-42, NIP-44, NIP-46 (including its NIP-04 link dependency), NIP-59 and NIP-17; no nostrdb, GTK/GObject, Signet service, FIPS or gateway. The pin packages NIP-44/46/59/17 as static archives, not P/Invoke DLL exports. It has native NIP-46 session APIs for the client- and signer-initiated directions, but the C consumer is not the [W5.7 versioned Windows facade](native-nostr-library-qualification.md#dd8-choice-and-handoff). In particular its session getters return allocations freed by C callers, not a managed ABI with allocator-paired release. Supply the facade upstream or in a separately versioned package: fixed-width signatures, explicit calling convention, allocator-paired release, opaque session handles, normalized EVENT/EOSE/OK/CLOSED/AUTH, and cancellation/drain semantics preventing callbacks after handle release. Qualify pinned ARM64 and x64 artifacts with a trimming-safe P/Invoke consumer, restricted DLL loading and signed MSIX packaging before adoption.

- **Signer settings and custody — BLOCKED.** Both real-signer directions, including CLOSED recovery, are **NOT RUN**. No signer UI was created (no DD8 component to evaluate); gateway DPAPI is untouched and is not evidence of separate signer custody.
- **Shared fixtures and live relay — NOT RUN.** No Windows adapter to run the existing Linux/macOS Go loopback exchange against. The shared NIP-59 seal/wrap and NIP-17 rumor/message vectors are still absent from `gateway-v4/vectors`; no cross-platform byte-parity result is claimed. Qualify both directions with a loopback signer and positive/negative AUTH-required publish and REQ recovery, EOSE, ID dedupe, exponential reconnect and explicit CLOSE using frame barriers, not sleeps. Verify key, URI-secret and plaintext log redaction separately.
- **Release gate and gateway boundary — unchanged.** `relay-chat` remains `unqualified` and `separate-transport` with no gateway methods/events in the desktop manifest. Windows gains no relay-chat entry point or path for gateway RPC, bearer tokens or outbox data. No Windows runtime isolation pass or G5 completion is claimed.
