# Exercise the exact C# source embedded in the installer, with ephemeral .NET keys.
$ErrorActionPreference = 'Stop'
$root = Join-Path $PSScriptRoot '../..'
$source = Get-Content -Raw (Join-Path $root 'apps/windows/Metiq.Core/Release/ReleaseManifest.cs')
Add-Type -TypeDefinition $source
$temp = [IO.Directory]::CreateTempSubdirectory('metiq-release-test-').FullName
function Assert-Rejected([scriptblock]$action, [string]$message) {
    try { & $action | Out-Null } catch {
        if ($_.ToString() -notmatch $message) { throw }
        return
    }
    throw "Unexpected acceptance: $message"
}
$rsa = [Security.Cryptography.RSA]::Create(2048)
$old = [Security.Cryptography.RSA]::Create(2048)
try {
    $tag = 'v1.2.3'
    $name = 'metiq-v1.2.3-windows-arm64.zip'
    $commit = '1' * 40
    $json = '{"schema_version":1,"tag":"' + $tag + '","commit":"' + $commit + '","artifacts":[{"name":"' +
        $name + '","os":"windows","arch":"arm64","component":"cli-daemon","size":3,"sha256":"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}]}'
    $manifest = [Text.Encoding]::UTF8.GetBytes($json)
    $algo = [Security.Cryptography.HashAlgorithmName]::SHA256
    $padding = [Security.Cryptography.RSASignaturePadding]::Pkcs1
    $sig = $rsa.SignData($manifest, $algo, $padding)
    $pins = @($old.ExportSubjectPublicKeyInfoPem(), $rsa.ExportSubjectPublicKeyInfoPem())
    $verified = [Metiq.Core.Release.ReleaseManifest]::Verify($manifest, $sig, $tag, $commit, $pins)
    [IO.File]::WriteAllText((Join-Path $temp $name), 'abc')
    $verified.VerifyAsset($temp, $name, 'windows', 'arm64', 'cli-daemon')
    $verified.CheckUpgrade('v1.2.3-rc.10')
    $verified.CheckLocalRollback('v1.2.4', $tag)
    Assert-Rejected { $verified.CheckUpgrade('v1.2.4') } 'downgrade'
    Assert-Rejected { $verified.CheckLocalRollback('v1.2.4', 'v1.2.2') } 'retained'
    Assert-Rejected { $verified.VerifyAsset($temp, 'missing', 'windows', 'arm64', 'cli-daemon') } 'Missing'
    [IO.File]::WriteAllText((Join-Path $temp $name), 'def')
    Assert-Rejected { $verified.VerifyAsset($temp, $name, 'windows', 'arm64', 'cli-daemon') } 'checksum'
    Assert-Rejected { [Metiq.Core.Release.ReleaseManifest]::Verify($manifest, $sig, $tag, $commit, @()) } 'No pinned'
    Assert-Rejected { [Metiq.Core.Release.ReleaseManifest]::Verify($manifest, $sig, 'v1.2.4', $commit, $pins) } 'Unexpected'
    foreach ($bad in @($json.Replace($name, '../bad'), $json.Replace('"schema_version":1', '"schema_version":1,"schema_version":1'))) {
        $bytes = [Text.Encoding]::UTF8.GetBytes($bad)
        Assert-Rejected { [Metiq.Core.Release.ReleaseManifest]::Verify($bytes, $sig, $tag, $commit, $pins) } 'Bad release manifest signature'
        $badSig = $rsa.SignData($bytes, $algo, $padding)
        Assert-Rejected { [Metiq.Core.Release.ReleaseManifest]::Verify($bytes, $badSig, $tag, $commit, $pins) } 'duplicate|Invalid'
    }
} finally {
    $rsa.Dispose()
    $old.Dispose()
    Remove-Item -LiteralPath $temp -Force -Recurse
}
Write-Output 'Windows .NET release verifier fixture passed'
