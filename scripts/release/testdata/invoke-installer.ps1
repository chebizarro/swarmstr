# The PowerShell host starts in a separate synthetic profile. Set the install
# profile only when entering the actual bootstrap; startup cache is not an
# installer write and must not share the directory under test.
$ErrorActionPreference = 'Stop'
$options = ConvertFrom-Json -InputObject $env:METIQ_TEST_INSTALL_OPTIONS -AsHashtable
Set-Variable -Name HOME -Value $env:METIQ_TEST_INSTALL_HOME -Scope Global -Force
$env:HOME = $env:METIQ_TEST_INSTALL_HOME
$env:USERPROFILE = $env:METIQ_TEST_INSTALL_HOME
$global:LASTEXITCODE = 0
& $env:METIQ_TEST_INSTALL_SCRIPT @options
exit $LASTEXITCODE
