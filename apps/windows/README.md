# Metiq for Windows (W5.3)

**Minimum:** Windows 11 24H2 (build 26100), ARM64 and x64. This is the qualification floor, not the Windows App SDK's oldest supported OS. It matches the SDK 26100 toolchain and first ARM64 test environment, without adding a downlevel matrix. The project pins Windows App SDK 1.8.260921001 and SDK BuildTools 10.0.26100.9457. x86 is not a target. WASAPI echo cancellation and other later integrations are not qualified here.

## Build and qualify

On Windows with .NET SDK 9 and Windows SDK 26100, from the repository root:

```powershell
dotnet test apps/windows/Metiq.sln -c Release --disable-build-servers -m:1
dotnet build apps/windows/Metiq.App -c Release -r win-arm64 --disable-build-servers -m:1
dotnet build apps/windows/Metiq.App -c Release -r win-arm64 --disable-build-servers -m:1 -p:Platform=ARM64 -p:EnableMsixTooling=true -p:GenerateAppxPackageOnBuild=true
```

Before producing MSIX, stage the matching offline [WakeSpotter package](Packages/WakeSpotter) using its build script. Use `win-x64` and `-p:Platform=x64` for x64 packaging. The ordinary build is unpackaged and requires the matching Windows App Runtime. The third command uses [single-project MSIX](https://learn.microsoft.com/en-us/windows/apps/windows-app-sdk/single-project-msix) and emits an **unsigned** internal package under `Metiq.App/AppPackages`.

Use the architecture-specific `.appinstaller` from a [signed release](../../docs/install/signed-releases.md) for a per-user install with updates. The installed MSIX carries a signed bootstrap and verified CLI archive for offline helper staging into `%USERPROFILE%\.local`. A portable PowerShell 7.4+ zip extracted under the user's profile can run the release's `install.ps1` without administrative rights. Windows PowerShell 5.1 alone cannot run the signed CLI verifier.

There is no C# case in the Unix `scripts/client-conformance.sh`; the Windows job is in `.github/workflows/client-conformance.yml`. The headless suite uses the shared signing and profile vectors and all top-level behavior traces. The nested `desktop-w1.1` handler captures are separate server evidence. Standalone commands:

```powershell
dotnet run -c Release --project apps/windows/Metiq.Conformance -- trace docs/protocols/schema/gateway-v4/traces
$daemon = Join-Path $env:TEMP "metiqd-w53-$PID.exe"
try {
  $env:CGO_ENABLED = '0'
  go build -o $daemon ./cmd/metiqd
  if ($LASTEXITCODE) { throw 'Could not build the fixture daemon' }
  dotnet run -c Release --project apps/windows/Metiq.Conformance -- live $daemon
  if ($LASTEXITCODE) { throw 'Windows live gate failed' }
} finally {
  Remove-Item -LiteralPath $daemon -ErrorAction SilentlyContinue
}
```

The live runner uses a real built daemon with synthetic credentials, an isolated bootstrap with `secret_backend: none`, a loopback relay/provider fixture, a startup event barrier, and process/tree cleanup. It does not qualify production relays/providers, a previous daemon version, or remote TLS deployment.

## Workspace and trust

- Nine native routes, per-window selection, and independently active contexts. Launch connects only the last selected profile. Close minimizes to the taskbar without disconnecting; Quit drains contexts without stopping the daemon. Later pages say unavailable instead of guessing methods.
- **Pair…** accepts an authorized single-use setup code. Choose explicit literal-loopback `ws` or remote `wss`. Leave **Request administrator access** off unless your operator issued a code that grants it. Reconnect uses the paired token’s server-approved scopes; sensitive methods may also need an explicit `device_id` ACL on the daemon. Remote certificates must pass system PKI; no redirects, plaintext fallback, or local bootstrap import. Codes are not saved or automatically retried. On failure, ask the operator to check the pairing before issuing another code.
- Profile JSON lives in sibling `Profiles`/`Profiles-v2` directories. A separate DPAPI vault keeps role- and binding-scoped keys and tokens. The token precedes profile publication. Removing a profile does not revoke the pairing. The store can read FIPS and relay-chat profiles, but neither dials as a Windows gateway.
- The core links the [generated feature tables](Metiq.App/Gateway/DesktopFeatures.g.cs); regenerate only with `go run ./internal/gateway/protocol/contract/cmd/desktop-features`. No Nostr library is needed for the gateway. W5.7 and W5.9 own library selection, signer and relay chat; the shell does not implement node capture.

See [the DD8 evaluation and interactive checks](WORKSPACE-REVIEW.md).

### Nostr signer (facade ABI 2)

**Settings → Nostr signer** is independent of daemon settings. A bunker pair saves its
transport key and URI in the current-user `nostr-signer/bunker.dpapi` slot, not
in the gateway credential vault. A `nostrconnect://` invite is saved separately
as `nostr-signer/invite.dpapi`. **Resume or check saved signer** resumes a pending
invite or verifies a completed pairing, including after app restart. One binding
is saved at a time. **Forget local signer** removes both slots; it does not revoke
authorization at the signer. The gateway never loads the facade.

For an unsigned development build, stage the architecture-matched DLL closure
from the pinned nostrc source using
[`build-nostrc-windows.ps1`](../../tests/qualification/native-nostr/build-nostrc-windows.ps1).
Pass the absolute staged directory as `-p:MetiqNostrcStage=C:\path\to\stage`
to the app build and tests. It copies those DLLs beside the app and enables the
facade vector test in the test project. The script checks PE machine types;
ARM64 and x64 stages must be built separately. Without a stage the app still
builds, but signer operations report the native component unavailable. This is
not a signed MSIX or a release dependency lock.

For private qualification, add `-p:MetiqExperimentalRelayChat=true` to the
unpackaged build. Grant the signer `sign_event:22242`, `sign_event:13`,
`nip44_encrypt`, and `nip44_decrypt` in addition to identity lookup. Open
**Settings → Experimental relay chat** and enter the independently
pinned daemon key, exact granted session, and 1–4 approved `wss` relays. Relay
acceptance is not a verified reply. Incomplete turns are never resent on reconnect.
This pane is not enabled in the shipping manifest or MSIX.

To run a private loopback smoke, set `METIQ_RELAY_CHAT_QUALIFICATION_ROOT`
to a fresh absolute scratch directory for the experimental app process. This
uses a separate instance key, disables desktop-wide registrations and allows
`ws` only on loopback for the invite and chat controls. Do not point it at a
regular Metiq data directory.

### Encrypted desktop cache

The app uses `Microsoft.Data.Sqlite.Core` with the SQLitePCLRaw SQLCipher
provider, not the default SQLite bundle. Build the SQLCipher 4.14.0
(SQLite 3.51.3) amalgamation on a POSIX build host:

```sh
bash apps/windows/prepare-sqlcipher.sh /path/to/sqlite3.c
```

On Windows, use the architecture-matched MSYS2 CLANGARM64 or CLANG64 clang
and OpenSSL packages. For ARM64:

```powershell
.\apps\windows\build-sqlcipher.ps1 -Amalgamation C:\path\to\sqlite3.c -MsysPrefix C:\msys64\clangarm64 -Architecture arm64
dotnet test apps/windows/Metiq.Tests -p:MetiqSqlCipherArch=arm64
```

For x64 use the CLANG64 prefix and `x64`. The DLL is bundled in the managed
build/publish output and keys live in the current-user DPAPI vault. See
[the desktop store notes](../../docs/clients/desktop-store.md).
