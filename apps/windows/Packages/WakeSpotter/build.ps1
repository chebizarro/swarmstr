param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("ARM64", "x64")]
    [string] $Architecture,
    [string] $MsysPrefix
)
$ErrorActionPreference = "Stop"
$Source = Join-Path $PSScriptRoot "..\..\..\linux\subprojects\metiq-wake"
$Build = Join-Path $PSScriptRoot "obj\native-$Architecture"
$Stage = Join-Path $PSScriptRoot "bin\$Architecture\wake-spotter"
if ($MsysPrefix) {
    $env:PATH = (Join-Path $MsysPrefix "bin") + ";" + $env:PATH
    $triple = & clang -dumpmachine
    $expected = if ($Architecture -eq "ARM64") { "^aarch64-" } else { "^x86_64-" }
    if ($LASTEXITCODE -ne 0 -or $triple -notmatch $expected) { throw "Wrong WakeSpotter compiler architecture" }
    cmake -S $Source -B $Build -G Ninja -DCMAKE_BUILD_TYPE=Release -DCMAKE_C_COMPILER=clang
} else {
    cmake -S $Source -B $Build -A $Architecture
}
if ($LASTEXITCODE) { exit $LASTEXITCODE }
cmake --build $Build --config Release --target wake-spotter-smoke --parallel 2
if ($LASTEXITCODE) { exit $LASTEXITCODE }
ctest --test-dir $Build -C Release --output-on-failure
if ($LASTEXITCODE) { exit $LASTEXITCODE }

cmake --install $Build --config Release --prefix $Stage
exit $LASTEXITCODE
