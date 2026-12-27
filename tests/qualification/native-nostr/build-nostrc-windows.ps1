# Build the pinned nostrc source archive in caller-owned scratch.
param(
    [Parameter(Mandatory=$true)][string]$Source,
    [Parameter(Mandatory=$true)][string]$Build,
    [Parameter(Mandatory=$true)][string]$Stage,
    [string]$MsysPrefix = 'C:\msys64\clangarm64',
    [ValidateSet('arm64','x64')][string]$Architecture = 'arm64'
)
$ErrorActionPreference = 'Stop'
$bin = Join-Path $MsysPrefix 'bin'
$env:Path = "$bin;$env:Path"
$machine = if ($Architecture -eq 'arm64') { 'AA64' } else { '8664' }
$target = if ($Architecture -eq 'arm64') { '^aarch64-' } else { '^x86_64-' }
$triple = & "$bin\clang.exe" -dumpmachine
if ($LASTEXITCODE -ne 0 -or $triple -notmatch $target) { throw 'Wrong native compiler architecture' }
if (Test-Path -LiteralPath $Stage) { throw 'Stage already exists' }

$options = @(
    '-DCMAKE_BUILD_TYPE=Release', '-DCMAKE_C_COMPILER=clang', '-DCMAKE_CXX_COMPILER=clang++',
    '-DBUILD_SHARED_LIBS=ON', '-DBUILD_NOSTR_FACADE=ON', '-DENABLE_NIP42=ON',
    '-DWITH_NOSTRDB=OFF', '-DLIBNOSTR_WITH_NOSTRDB=OFF', '-DENABLE_NIP57=OFF',
    '-DBUILD_TESTING=ON', '-DBUILD_TESTING_FRAMEWORK=OFF', '-DLIBNOSTR_BUILD_TESTS=OFF',
    '-DSIGNET_ENABLE=OFF', '-DBUILD_RELAYD=OFF', '-DBUILD_FIPS=OFF', '-DBUILD_APPS=OFF',
    '-DBUILD_LIBHANAMI=OFF', '-DBUILD_NOSTR_GOBJECT=OFF', '-DBUILD_LIBMARMOT=OFF',
    '-DBUILD_MARMOT_GOBJECT=OFF', '-DBUILD_NOSTR_GTK=OFF', '-DBUILD_LIBBLOSSOM=OFF',
    '-DBUILD_LIBPORTHOME=OFF', '-DBUILD_LIBVAULT=OFF', '-DBUILD_LIBVAULT_MARMOT=OFF',
    '-DENABLE_BUD02=OFF', '-DNOSTR_WITH_GLIB=OFF', '-DENABLE_NIP55L=OFF',
    "-DCMAKE_PROJECT_INCLUDE=$PSScriptRoot/nostrc-probe.cmake"
)
cmake -S $Source -B $Build -G Ninja @options
Write-Host "nostrc configure exit $LASTEXITCODE"
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
cmake --build $Build --parallel 2 --target test_nostr_facade test_nip44_vectors metiq-nostrc-facade-signer
Write-Host "nostrc build exit $LASTEXITCODE"
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# Stage only the recursive PE import closure, not all of MSYS2 bin.
$built = @{}
Get-ChildItem -LiteralPath $Build -Recurse -File -Filter '*.dll' | ForEach-Object {
    if ($built.ContainsKey($_.Name)) { throw "Ambiguous DLL $($_.Name)" }
    $built[$_.Name] = $_.FullName
}
New-Item -ItemType Directory -Path $Stage | Out-Null
$work = [System.Collections.Generic.Queue[string]]::new()
$work.Enqueue('libnostr-facade.dll')
$seen = @{}
while ($work.Count) {
    $dll = $work.Dequeue()
    if ($seen.ContainsKey($dll)) { continue }
    $seen[$dll] = $true
    if ($dll -match '^(api-ms-win-|ext-ms-win-)') { continue }
    if ($built.ContainsKey($dll)) { $path = $built[$dll] }
    elseif (Test-Path -LiteralPath (Join-Path $bin $dll)) { $path = Join-Path $bin $dll }
    elseif (Test-Path -LiteralPath (Join-Path "$env:SystemRoot\System32" $dll)) { continue }
    else { throw "Unresolved DLL $dll" }
    $pe = & "$bin\llvm-readobj.exe" --file-headers --coff-imports $path
    if ($LASTEXITCODE -ne 0 -or -not ($pe -match "Machine: .*\(0x$machine\)")) {
        throw "Wrong PE architecture or unreadable DLL: $path"
    }
    Copy-Item -LiteralPath $path -Destination $Stage
    foreach ($line in $pe) {
        if ($line -match '^\s+Name: ([a-zA-Z0-9._+-]+\.dll)$') { $work.Enqueue($Matches[1]) }
    }
}
Get-ChildItem -LiteralPath $Stage -Filter '*.dll' | Select-Object Name,Length | Format-Table -AutoSize
Write-Host "Native DLL closure: $((Get-ChildItem -LiteralPath $Stage -Filter '*.dll' | Measure-Object Length -Sum).Sum) bytes"

ctest --test-dir $Build -R '^test_nostr_facade$|^test_nostrc_windows_link_imports$' --output-on-failure
Write-Host "Native facade tests exit $LASTEXITCODE"
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
$env:Path = "$(Resolve-Path -LiteralPath $Stage);$bin;$env:Path"
$vectors = (Resolve-Path -LiteralPath (Join-Path $Build 'nips\nip44\test_nip44_vectors.exe')).Path
Push-Location $Source
try {
    & $vectors
    Write-Host "Native NIP-44 vectors exit $LASTEXITCODE"
    exit $LASTEXITCODE
} finally { Pop-Location }
