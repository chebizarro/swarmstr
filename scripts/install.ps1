# metiq installer for Windows (PowerShell 7.4+)
# Download the rendered install.ps1 from the official GitHub release.
# Run: pwsh -File install.ps1 [-Tag v1.0.0]

param(
    [string]$Tag       = "latest",
    [string]$Prefix    = "",
    [switch]$NoOnboard,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

# ── Colours ───────────────────────────────────────────────────────────────────
$ACCENT  = "`e[38;2;100;180;255m"   # nostr-blue
$SUCCESS = "`e[38;2;0;229;180m"     # teal
$WARN    = "`e[38;2;255;176;32m"    # amber
$ERR     = "`e[38;2;230;57;70m"     # red
$MUTED   = "`e[38;2;90;100;128m"    # dim
$NC      = "`e[0m"

function Write-Info    { param([string]$m) Microsoft.PowerShell.Utility\Write-Host "${MUTED}·${NC} $m" }
function Write-Success { param([string]$m) Microsoft.PowerShell.Utility\Write-Host "${SUCCESS}✓${NC} $m" }
function Write-Warn    { param([string]$m) Microsoft.PowerShell.Utility\Write-Host "${WARN}!${NC} $m" }
function Write-Err     { param([string]$m) Microsoft.PowerShell.Utility\Write-Host "${ERR}✗${NC} $m" }

function Write-Banner {
    Microsoft.PowerShell.Utility\Write-Host ""
    Microsoft.PowerShell.Utility\Write-Host "${ACCENT}  ⚡ metiq installer${NC}"
    Microsoft.PowerShell.Utility\Write-Host "${MUTED}  Nostr-native AI agent daemon.${NC}"
    Microsoft.PowerShell.Utility\Write-Host ""
}

# ── Constants ─────────────────────────────────────────────────────────────────
$GitHubRepo = if ($env:GITHUB_REPO) { $env:GITHUB_REPO } else { "chebizarro/swarmstr" } # Rendered release identity.
# BEGIN GENERATED WINDOWS TRUST
[string[]]$ReleasePins = @()
$ReleaseVerifier = ''
# END GENERATED WINDOWS TRUST
$ConfigDir  = Join-Path $env:USERPROFILE ".metiq"
$EnvFile    = Join-Path $ConfigDir ".env"

Write-Banner

# ── Platform detection ────────────────────────────────────────────────────────
$Arch = $env:PROCESSOR_ARCHITECTURE
$GoArch = switch ($Arch) {
    "AMD64"   { "amd64" }
    "ARM64"   { "arm64" }
    default   { Write-Err "Unsupported architecture: $Arch"; exit 1 }
}
Write-Success "Detected: windows/$GoArch"

# ── Resolve install location ──────────────────────────────────────────────────
if ([string]::IsNullOrEmpty($Prefix)) {
    $Prefix = Join-Path $env:USERPROFILE ".local"
}
$BinDir = Join-Path $Prefix "bin"

$Dest = Join-Path $BinDir "metiqd.exe"
if ($DryRun) {
    Write-Info "[DRY RUN] Verify the signed Windows archive for $Tag and install to $BinDir"
    return
}

if ($ReleasePins.Length -eq 0) { throw "No pinned production RSA release keys; use the rendered installer" }
if ($PSVersionTable.PSVersion -lt [version]'7.4') { throw "Signed installs require PowerShell 7.4 or newer" }
if ($GitHubRepo -cnotmatch '\A[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\z') { throw "Invalid GitHub repository" }
if (-not ('Metiq.Core.Release.ReleaseManifest' -as [type])) {
    Add-Type -TypeDefinition $ReleaseVerifier
}
if ($Tag -ceq "latest") {
    $Tag = (Invoke-RestMethod -Uri "https://api.github.com/repos/$GitHubRepo/releases/latest").tag_name
}
[Metiq.Core.Release.ReleaseManifest]::ValidateTag($Tag)
$BaseUrl = "https://github.com/$GitHubRepo/releases/download/$Tag"
$Asset = "metiq-$Tag-windows-$GoArch.zip"
$Work = [System.IO.Directory]::CreateTempSubdirectory('metiq-install-').FullName
try {
    foreach ($name in @('manifest.json', 'manifest.json.sig')) {
        Invoke-WebRequest -Uri "$BaseUrl/$name" -OutFile (Join-Path $Work $name)
    }
    $manifest = [Metiq.Core.Release.ReleaseManifest]::Verify(
        [IO.File]::ReadAllBytes((Join-Path $Work 'manifest.json')),
        [IO.File]::ReadAllBytes((Join-Path $Work 'manifest.json.sig')), $Tag, $null, $ReleasePins)
    if (Test-Path -LiteralPath $Dest) {
        $installed = & $Dest --version
        if ($LASTEXITCODE -ne 0 -or $installed -cnotmatch '^metiqd\s+v?([^\s]+)') {
            throw "Cannot determine the installed version"
        }
        $manifest.CheckUpgrade("v$($Matches[1])")
    }
    $manifest.RequireAsset($Asset, 'windows', $GoArch, 'cli-daemon')
    $archivePath = Join-Path $Work $Asset
    Invoke-WebRequest -Uri "$BaseUrl/$Asset" -OutFile $archivePath
    $manifest.VerifyAsset($Work, $Asset, 'windows', $GoArch, 'cli-daemon')

    $archive = [IO.Compression.ZipFile]::OpenRead($archivePath)
    try {
        $names = @($archive.Entries | ForEach-Object { $_.FullName })
        if ($names.Count -ne 2 -or $names -cnotcontains 'metiq.exe' -or $names -cnotcontains 'metiqd.exe') {
            throw "Unexpected CLI archive contents"
        }
        foreach ($entry in $archive.Entries) {
            [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, (Join-Path $Work $entry.FullName))
        }
    } finally { $archive.Dispose() }
    New-Item -ItemType Directory -Path $BinDir -Force | Out-Null
    foreach ($name in @('metiq.exe', 'metiqd.exe')) {
        Move-Item -Force -LiteralPath (Join-Path $Work $name) -Destination (Join-Path $BinDir $name)
    }
    Write-Success "Installed to $BinDir"
} finally {
    Remove-Item -LiteralPath $Work -Force -Recurse
}

# ── Create config dir and .env ────────────────────────────────────────────────
if (!$DryRun) {
    if (!(Test-Path $ConfigDir)) {
        New-Item -ItemType Directory -Path $ConfigDir -Force | Out-Null
        Write-Success "Created config dir: $ConfigDir"
    }
    if (!(Test-Path $EnvFile)) {
        @"
# metiq environment configuration
# Edit this file and fill in the values you need.

# ── Nostr ─────────────────────────────────────────────────────────────────────
# Your agent's Nostr private key (hex or nsec bech32)
#METIQ_NOSTR_KEY=

# Relay URLs (comma-separated)
#METIQ_NOSTR_RELAYS=wss://<relay-1>,wss://<relay-2>,wss://<relay-3>

# ── LLM providers ─────────────────────────────────────────────────────────────
#ANTHROPIC_API_KEY=
#OPENAI_API_KEY=
#GEMINI_API_KEY=
#XAI_API_KEY=
#GROQ_API_KEY=
#MISTRAL_API_KEY=
#OPENROUTER_API_KEY=
#TOGETHER_API_KEY=

# Default model (e.g. claude-sonnet-4-5, gpt-4o, gemini-2.0-flash, grok-3)
#METIQ_DEFAULT_MODEL=claude-sonnet-4-5

# ── Browser sandbox (optional) ────────────────────────────────────────────────
#METIQ_BROWSER_URL=http://localhost:3500

# ── Skills ───────────────────────────────────────────────────────────────────
#METIQ_MANAGED_SKILLS_DIR=%USERPROFILE%\.metiq\skills
"@ | Set-Content -Path $EnvFile -Encoding UTF8
        Write-Success "Created $EnvFile"
    }
}

# ── Add BinDir to user PATH ───────────────────────────────────────────────────
function Add-ToUserPath {
    param([string]$Dir)
    $currentPath = [Environment]::GetEnvironmentVariable("Path", "User")
    if ($currentPath -notlike "*$Dir*") {
        [Environment]::SetEnvironmentVariable("Path", "$currentPath;$Dir", "User")
        Write-Info "Added $Dir to user PATH (restart shell to take effect)"
    }
}

if (!$DryRun) {
    Add-ToUserPath -Dir $BinDir
}

# ── Done ──────────────────────────────────────────────────────────────────────
Microsoft.PowerShell.Utility\Write-Host ""
Microsoft.PowerShell.Utility\Write-Host "${ACCENT}⚡ metiq installed!${NC}"
Microsoft.PowerShell.Utility\Write-Host ""
Write-Info "Config:  $EnvFile"
Write-Info "Binary:  $Dest"
Microsoft.PowerShell.Utility\Write-Host ""
Write-Info "Next steps:"
Write-Info "  1. Edit $EnvFile with your Nostr key + API keys"
Write-Info "  2. Run:  metiqd"
Write-Info "  3. Send a DM on Nostr to your agent's pubkey"
Microsoft.PowerShell.Utility\Write-Host ""
