# Run with the architecture-matched MSYS2 clang/OpenSSL prefix available.
param(
    [Parameter(Mandatory=$true)][string]$Amalgamation,
    [Parameter(Mandatory=$true)][string]$MsysPrefix,
    [Parameter(Mandatory=$true)][ValidateSet("arm64","x64")][string]$Architecture
)
$ErrorActionPreference = "Stop"
$env:PATH = (Join-Path $MsysPrefix "bin") + ";" + $env:PATH
$destination = Join-Path $PSScriptRoot "native/$Architecture"
New-Item -ItemType Directory -Force $destination | Out-Null
& (Join-Path $MsysPrefix "bin/clang.exe") -shared -O2 -DSQLITE_HAS_CODEC -DSQLITE_TEMP_STORE=3 -DHAVE_STDINT_H=1 `
    -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_EXTRA_INIT=sqlcipher_extra_init `
    -DSQLITE_EXTRA_SHUTDOWN=sqlcipher_extra_shutdown '-DSQLITE_API=__declspec(dllexport)' `
    "-I$MsysPrefix/include" $Amalgamation (Join-Path $MsysPrefix "lib/libcrypto.a") `
    -lws2_32 -lcrypt32 -ladvapi32 -lbcrypt -o (Join-Path $destination "sqlcipher.dll")
if ($LASTEXITCODE -ne 0) { throw "SQLCipher native build failed: $LASTEXITCODE" }
Copy-Item (Join-Path $PSScriptRoot "../../docs/clients/SQLCipher-LICENSE") $destination
Copy-Item (Join-Path $MsysPrefix "share/licenses/openssl/LICENSE") (Join-Path $destination "OpenSSL-LICENSE")
