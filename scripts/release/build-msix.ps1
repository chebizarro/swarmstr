# Build a single-architecture MSIX from the tested, Authenticode-signed CLI.
# Supply a matching SDK, staged SQLCipher, and staged WakeSpotter.
param(
    [Parameter(Mandatory=$true)][string]$Tag,
    [Parameter(Mandatory=$true)][ValidateSet('x64','arm64')][string]$Architecture,
    [Parameter(Mandatory=$true)][string]$CliArchive,
    [Parameter(Mandatory=$true)][string]$HelperManifestDir,
    [Parameter(Mandatory=$true)][string]$Output,
    [string]$NostrcStage
)
$ErrorActionPreference = 'Stop'
if ($Tag -cnotmatch '^v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]?)\.(0|[1-9][0-9]?)(?:-(alpha|beta|rc)\.(0|[1-9][0-9]{0,4}))?$') {
    throw 'Invalid release tag'
}
$Revision = 65535
if ($Matches[4]) {
    $Sequence = [int]$Matches[5]
    if ($Sequence -ge 20000) { throw 'MSIX prerelease sequence must be less than 20000' }
    $Revision = @{alpha=0;beta=20000;rc=40000}[$Matches[4]] + $Sequence
}
$Version = "$($Matches[1]).$($Matches[2]).$($Matches[3]).$Revision"
$Platform = if ($Architecture -eq 'arm64') { 'ARM64' } else { 'x64' }
$GoArch = if ($Architecture -eq 'arm64') { 'arm64' } else { 'amd64' }
$Root = (Resolve-Path "$PSScriptRoot/../..").Path
$Manifest = Join-Path $Root 'apps/windows/Metiq.App/Package.appxmanifest'
$Identity = Get-Content -Raw (Join-Path $Root 'internal/releasetrust/release-identity.json') | ConvertFrom-Json
$Original = [IO.File]::ReadAllBytes($Manifest)
$Output = [IO.Path]::GetFullPath($Output)
$Work = Join-Path $env:TEMP ("metiq-msix-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory $Work | Out-Null
try {
    Expand-Archive -LiteralPath $CliArchive -DestinationPath "$Work/cli"
    $Bootstrap = Join-Path $Work 'cli/metiq.exe'
    $Signature = Get-AuthenticodeSignature -LiteralPath $Bootstrap
    if ($Signature.Status -ne 'Valid') { throw 'CLI archive bootstrap is not trusted by Windows' }
    $Sha = [Security.Cryptography.SHA256]::Create()
    try { $Pin = [BitConverter]::ToString($Sha.ComputeHash($Signature.SignerCertificate.RawData)).Replace('-', '') }
    finally { $Sha.Dispose() }
    if ($Pin -notin $Identity.windows_signer_sha256) { throw 'CLI bootstrap signer does not match a release pin' }
    $HelperStage = New-Item -ItemType Directory "$Work/helpers"
    Copy-Item -LiteralPath $Bootstrap -Destination $HelperStage.FullName
    Copy-Item -LiteralPath $CliArchive -Destination (Join-Path $HelperStage "metiq-$Tag-windows-$GoArch.zip")
    foreach ($Name in @('manifest.json', 'manifest.json.sig')) {
        Copy-Item -LiteralPath (Join-Path $HelperManifestDir $Name) -Destination $HelperStage.FullName
    }
    [xml]$Xml = Get-Content -Raw -LiteralPath $Manifest
    $Xml.Package.Identity.Publisher = $Signature.SignerCertificate.Subject
    $Xml.Package.Identity.Version = $Version
    $Xml.Save($Manifest)
    $args = @('build', "$Root/apps/windows/Metiq.App", '-c', 'Release', '-r', "win-$Architecture",
        '--disable-build-servers', '-m:1', "-p:Platform=$Platform", "-p:MetiqSqlCipherArch=$Architecture",
        '-p:EnableMsixTooling=true', '-p:GenerateAppxPackageOnBuild=true', '-p:AppxAutoIncrementPackageRevision=false',
        "-p:AppxPackageDir=$Work/packages/", "-p:MetiqHelperStage=$($HelperStage.FullName)")
    if ($NostrcStage) { $args += "-p:MetiqNostrcStage=$NostrcStage" }
    & dotnet @args
    if ($LASTEXITCODE -ne 0) { throw "MSIX build failed: $LASTEXITCODE" }
    $Package = @(Get-ChildItem "$Work/packages" -File -Recurse -Filter '*.msix')
    if ($Package.Count -ne 1) { throw 'Expected one MSIX' }
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $Zip = [IO.Compression.ZipFile]::OpenRead($Package[0].FullName)
    try {
        foreach ($Required in @('helpers/metiq.exe', "helpers/metiq-$Tag-windows-$GoArch.zip",
                               'helpers/manifest.json', 'helpers/manifest.json.sig',
                               'wake-spotter/metiq-wake.dll', 'sqlcipher.dll')) {
            if (!($Zip.Entries | Where-Object { $_.FullName.Replace('\', '/') -ceq $Required })) {
                throw "MSIX is missing $Required"
            }
        }
    } finally { $Zip.Dispose() }
    New-Item -ItemType Directory -Force $Output | Out-Null
    Copy-Item -LiteralPath $Package[0].FullName -Destination (Join-Path $Output "Metiq-$Tag-windows-$GoArch.msix")
} finally {
    [IO.File]::WriteAllBytes($Manifest, $Original)
    Remove-Item -LiteralPath $Work -Force -Recurse
}
