param(
    [string]$Stage = $PSScriptRoot,
    [ValidateSet('MARFUSIOS', 'NNOSTR', 'RUST')]
    [string[]]$Candidates = @('MARFUSIOS', 'NNOSTR', 'RUST'),
    [string]$Vectors = (Join-Path $Stage 'nip44.vectors.json')
)
$ErrorActionPreference = 'Stop'
# Run the staged copy only in a dedicated disposable directory; never in an app checkout.
$scratch = Join-Path $Stage ('probe-' + [Guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $scratch
$env:DOTNET_CLI_HOME = Join-Path $scratch 'cli'
$env:NUGET_PACKAGES = Join-Path $scratch 'packages'
$env:NUGET_HTTP_CACHE_PATH = Join-Path $scratch 'http'
$env:NUGET_PLUGINS_CACHE_PATH = Join-Path $scratch 'plugins'
$env:DOTNET_CLI_TELEMETRY_OPTOUT = '1'
$env:DOTNET_NOLOGO = '1'
$env:NUGET_SCRATCH = Join-Path $scratch 'nuget-scratch'
$env:MSBUILDDISABLENODEREUSE = '1'
$failures = 0
try {
    dotnet --version
    foreach ($candidate in $Candidates) {
        $project = Join-Path $scratch $candidate
        $null = New-Item -ItemType Directory -Path $project
        Copy-Item (Join-Path $Stage 'Probe.csproj'), (Join-Path $Stage 'Program.cs') $project
        foreach ($rid in @('win-arm64', 'win-x64')) {
            Write-Output "=== $candidate $rid Release / self-contained / trimmed ==="
            $out = Join-Path $project $rid
            dotnet publish (Join-Path $project 'Probe.csproj') -p:Candidate=$candidate -c Release --self-contained -p:PublishTrimmed=true -r $rid -o $out --source https://api.nuget.org/v3/index.json --disable-build-servers -m:1 -v:minimal
            if ($LASTEXITCODE -ne 0) {
                Write-Output "FAIL publish ($LASTEXITCODE); runtime NOT_RUN"
                $failures++
                continue
            }
            $size = (Get-ChildItem $out -File -Recurse | Measure-Object Length -Sum).Sum
            Write-Output "Probe output bytes (includes .NET runtime; not MSIX size): $size"
            Get-ChildItem $out -Filter '*nostr*.dll' | ForEach-Object { Write-Output "$($_.Name) $($_.Length) bytes" }
            & (Join-Path $out 'Probe.exe') $Vectors
            if ($LASTEXITCODE -ne 0) { $failures++ }
        }
    }
} finally {
    dotnet build-server shutdown
    # PowerShell 5.1's recursive provider can hit MAX_PATH in NuGet packages.
    $extendedPath = '\\?\' + $scratch
    cmd.exe /d /c rmdir /s /q "`"$extendedPath`""
    if ($LASTEXITCODE -ne 0 -or (Test-Path -LiteralPath $scratch)) {
        throw "Failed to remove qualification scratch: $scratch"
    }
    Write-Output 'Probe scratch removed: True'
}
if ($failures -gt 0) { exit 1 }
