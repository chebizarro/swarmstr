param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("ARM64", "x64")]
    [string] $Architecture
)
$ErrorActionPreference = "Stop"
$Source = Join-Path $PSScriptRoot "..\..\..\linux\subprojects\metiq-wake"
$Build = Join-Path $PSScriptRoot "obj\native-$Architecture"
$Stage = Join-Path $PSScriptRoot "bin\$Architecture\wake-spotter"
cmake -S $Source -B $Build -A $Architecture
if ($LASTEXITCODE) { exit $LASTEXITCODE }
cmake --build $Build --config Release --target wake-spotter-smoke --parallel 2
if ($LASTEXITCODE) { exit $LASTEXITCODE }
ctest --test-dir $Build -C Release --output-on-failure
if ($LASTEXITCODE) { exit $LASTEXITCODE }

cmake --install $Build --config Release --prefix $Stage
exit $LASTEXITCODE
