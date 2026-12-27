# Sign an MSIX with the same pinned identity used for the CLI bootstrap.
param([Parameter(Mandatory=$true)][string]$Path)
$ErrorActionPreference = 'Stop'
$Identity = Get-Content -Raw "$PSScriptRoot/../../internal/releasetrust/release-identity.json" | ConvertFrom-Json
$Credentials = $env:METIQ_WINDOWS_SIGN_CREDENTIALS | ConvertFrom-Json
$Flags = [Security.Cryptography.X509Certificates.X509KeyStorageFlags]::UserKeySet -bor
    [Security.Cryptography.X509Certificates.X509KeyStorageFlags]::PersistKeySet
$Cert = [Security.Cryptography.X509Certificates.X509Certificate2]::new(
    [Convert]::FromBase64String($Credentials.pkcs12_base64), $Credentials.password, $Flags)
$Store = [Security.Cryptography.X509Certificates.X509Store]::new('My', 'CurrentUser')
$Added = $false
try {
    $Sha = [Security.Cryptography.SHA256]::Create()
    try { $Pin = [BitConverter]::ToString($Sha.ComputeHash($Cert.RawData)).Replace('-', '') }
    finally { $Sha.Dispose() }
    if (!$Cert.HasPrivateKey -or $Pin -notin $Identity.windows_signer_sha256) {
        throw 'MSIX signing identity does not match the pinned Windows release certificate'
    }
    $Kit = Join-Path ${env:ProgramFiles(x86)} 'Windows Kits/10/bin'
    $Tool = Get-ChildItem "$Kit/*/x64/signtool.exe" | Sort-Object FullName -Descending | Select-Object -First 1
    if (!$Tool) { throw 'Windows SDK SignTool not found' }
    $Store.Open('ReadWrite')
    if ($Store.Certificates.Find('FindByThumbprint', $Cert.Thumbprint, $false).Count -ne 0) {
        throw 'Refusing to replace an existing certificate in the signing store'
    }
    $Store.Add($Cert)
    $Added = $true
    & $Tool.FullName sign /sha1 $Cert.Thumbprint /fd SHA256 /td SHA256 /tr https://timestamp.digicert.com $Path
    if ($LASTEXITCODE -ne 0) { throw "MSIX signing failed: $LASTEXITCODE" }
    & $Tool.FullName verify /pa $Path
    if ($LASTEXITCODE -ne 0) { throw "MSIX signature verification failed: $LASTEXITCODE" }
} finally {
    if ($Added) { Remove-Item "Cert:/CurrentUser/My/$($Cert.Thumbprint)" -DeleteKey }
    $Store.Dispose()
    $Cert.Dispose()
}
