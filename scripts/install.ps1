# metiq installer for Windows (PowerShell 7.4+)
# Download the rendered install.ps1 from the official GitHub release.
# Run: pwsh -File install.ps1 [-Tag v1.0.0]

param(
    [string]$Tag       = "latest",
    [string]$Prefix    = "",
    [switch]$NoOnboard,
    [string]$BaseUrl = "",
    [switch]$NoService,
    [switch]$Desktop,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"
$GitHubRepo = "chebizarro/swarmstr" # Rendered release identity.
# BEGIN GENERATED WINDOWS TRUST
[string[]]$ReleasePins = @()
$ReleaseVerifier = ''
# END GENERATED WINDOWS TRUST

$GoArch = switch ([Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()) {
    'X64' { 'amd64' }
    'Arm64' { 'arm64' }
    default { throw "Unsupported Windows architecture" }
}
if (!$Prefix) { $Prefix = Join-Path $env:USERPROFILE ".local" }
if ($DryRun) {
    Write-Host "dry run: Windows/$GoArch, release $Tag, prefix $Prefix; no downloads, writes or service changes"
    return
}
if ($ReleasePins.Length -eq 0) { throw "No pinned production RSA release keys; use the rendered installer" }
if ($PSVersionTable.PSVersion -lt [version]'7.4') { throw "Signed installs require PowerShell 7.4 or newer" }
if ($BaseUrl -and $Tag -ceq 'latest') { throw "An HTTPS mirror requires -Tag" }
if (!(Get-Command curl.exe -ErrorAction SilentlyContinue)) { throw "curl.exe is required" }
if (-not ('Metiq.Core.Release.ReleaseManifest' -as [type])) {
    Add-Type -TypeDefinition $ReleaseVerifier
}

function Fetch([string]$Url, [string]$Dest) {
    if (!$Url.StartsWith('https://', [StringComparison]::Ordinal)) { throw 'Release assets require HTTPS' }
    $ca = @()
    if ($env:CURL_CA_BUNDLE) { $ca = @('--cacert', $env:CURL_CA_BUNDLE) }
    & curl.exe -q @ca --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL --max-redirs 5 --connect-timeout 15 --output $Dest -- $Url
    if ($LASTEXITCODE -ne 0) { throw "Release download failed ($LASTEXITCODE)" }
}

$Work = [IO.Directory]::CreateTempSubdirectory('metiq-install-').FullName
try {
    if ($Tag -ceq 'latest') {
        $lookup = Join-Path $Work 'latest.json'
        Fetch "https://api.github.com/repos/$GitHubRepo/releases/latest" $lookup
        $Tag = (Get-Content -Raw -LiteralPath $lookup | ConvertFrom-Json).tag_name
    }
    [Metiq.Core.Release.ReleaseManifest]::ValidateTag($Tag)
    if (!$BaseUrl) { $BaseUrl = "https://github.com/$GitHubRepo/releases/download/$Tag" }
    $BaseUrl = $BaseUrl.TrimEnd('/')
    $Asset = "metiq-$Tag-windows-$GoArch.zip"
    foreach ($name in @('manifest.json', 'manifest.json.sig')) {
        Fetch "$BaseUrl/$name" (Join-Path $Work $name)
    }
    $manifest = [Metiq.Core.Release.ReleaseManifest]::Verify(
        [IO.File]::ReadAllBytes((Join-Path $Work 'manifest.json')),
        [IO.File]::ReadAllBytes((Join-Path $Work 'manifest.json.sig')), $Tag, $null, $ReleasePins)
    $manifest.RequireAsset($Asset, 'windows', $GoArch, 'cli-daemon')
    $archivePath = Join-Path $Work $Asset
    Fetch "$BaseUrl/$Asset" $archivePath
    $manifest.VerifyAsset($Work, $Asset, 'windows', $GoArch, 'cli-daemon')

    $archive = [IO.Compression.ZipFile]::OpenRead($archivePath)
    $helper = Join-Path $Work 'metiq.exe'
    try {
        $names = @($archive.Entries | ForEach-Object { $_.FullName })
        if ($names.Count -ne 2 -or $names -cnotcontains 'metiq.exe' -or $names -cnotcontains 'metiqd.exe') {
            throw 'Unsafe path or incomplete CLI archive'
        }
        foreach ($entry in $archive.Entries) {
            $type = ($entry.ExternalAttributes -shr 16) -band 0xf000
            if ($type -notin @(0, 0x8000) -or $entry.Length -le 0 -or $entry.Length -gt 512MB) {
                throw 'Non-regular or oversized CLI archive entry'
            }
        }
        [IO.Compression.ZipFileExtensions]::ExtractToFile($archive.GetEntry('metiq.exe'), $helper)
    } finally { $archive.Dispose() }

    $installArgs = @('install-release', '--verified-dir', $Work, '--prefix', $Prefix, '--tag', $Tag)
    if ($NoOnboard -or $Desktop) { $installArgs += '--no-onboard' }
    if ($NoService) { $installArgs += '--no-service' }
    # Run the verified helper in a short-lived host. When this host exits,
    # its native-command handles are closed before we remove the helper image.
    # Native invocation in both hosts preserves console input and output streams.
    $previousInvocation = $env:METIQ_BOOTSTRAP_INVOCATION
    try {
        $env:METIQ_BOOTSTRAP_INVOCATION = ConvertTo-Json -Compress -InputObject @{ Path = $helper; Args = $installArgs }
        & (Join-Path $PSHOME 'pwsh.exe') -NoLogo -NoProfile -OutputFormat Text -Command {
            $ErrorActionPreference = 'Stop'
            $invocation = ConvertFrom-Json -InputObject $env:METIQ_BOOTSTRAP_INVOCATION
            Remove-Item Env:METIQ_BOOTSTRAP_INVOCATION
            $helperArgs = @($invocation.Args)
            & $invocation.Path @helperArgs
            exit $LASTEXITCODE
        }
        if ($LASTEXITCODE -ne 0) { throw "Install transaction failed ($LASTEXITCODE)" }
    } finally {
        [Environment]::SetEnvironmentVariable('METIQ_BOOTSTRAP_INVOCATION', $previousInvocation)
    }

    if ($Desktop) {
        $desktopAsset = "Metiq-$Tag-windows-$GoArch.msix"
        $manifest.RequireAsset($desktopAsset, 'windows', $GoArch, 'desktop')
        $desktopPath = Join-Path $Work $desktopAsset
        Fetch "$BaseUrl/$desktopAsset" $desktopPath
        $manifest.VerifyAsset($Work, $desktopAsset, 'windows', $GoArch, 'desktop')
        $feedAsset = "Metiq-windows-$GoArch.appinstaller"
        $manifest.RequireAsset($feedAsset, 'windows', $GoArch, 'desktop')
        $feedPath = Join-Path $Work $feedAsset
        Fetch "$BaseUrl/$feedAsset" $feedPath
        $manifest.VerifyAsset($Work, $feedAsset, 'windows', $GoArch, 'desktop')
        # Appx is an inbox Windows PowerShell module, not a PowerShell 7 dependency.
        $env:METIQ_VERIFIED_APPINSTALLER = $feedPath
        try {
            & "$env:SystemRoot/System32/WindowsPowerShell/v1.0/powershell.exe" -NoProfile -Command '$ErrorActionPreference = "Stop"; Add-AppxPackage -AppInstallerFile -Path $env:METIQ_VERIFIED_APPINSTALLER'
            if ($LASTEXITCODE -ne 0) { throw "App Installer failed ($LASTEXITCODE)" }
        } finally {
            Remove-Item Env:METIQ_VERIFIED_APPINSTALLER
        }
    }
} finally {
    Remove-Item -LiteralPath $Work -Force -Recurse
}
