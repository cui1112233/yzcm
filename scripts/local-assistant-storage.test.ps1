$ErrorActionPreference = 'Stop'
$helper = Join-Path $PSScriptRoot 'local-assistant-storage.ps1'
if (-not (Test-Path -LiteralPath $helper)) { throw 'Encrypted assistant storage loader is missing.' }
. $helper
if ((Get-LocalAssistantStoragePath) -ne (Join-Path (Split-Path -Parent $PSScriptRoot) '.local-review/private/assistant-attachment-tos.dpapi')) { throw 'Default storage path differs from the normal checkout.' }
$root = Join-Path ([IO.Path]::GetTempPath()) ('assistant-storage-' + [guid]::NewGuid().ToString('N'))
$path = Join-Path $root 'storage.dpapi'
$keys = @('ENDPOINT','REGION','BUCKET','ACCESS_KEY_ID','SECRET_ACCESS_KEY')
$saved = @{}
foreach ($key in $keys) { $saved[$key] = [Environment]::GetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key, 'Process') }
try {
  $values = @{ ENDPOINT='https://example.invalid'; REGION='test'; BUCKET='private-test'; ACCESS_KEY_ID=('fake-' + [guid]::NewGuid()); SECRET_ACCESS_KEY=('fake-' + [guid]::NewGuid()) }
  Save-LocalAssistantStorage -Values $values -Path $path
  $before = [IO.File]::ReadAllText($path)
  $rejected = $false
  try { Save-LocalAssistantStorage -Values @{ ENDPOINT='partial' } -Path $path } catch { $rejected = $true }
  if (-not $rejected -or [IO.File]::ReadAllText($path) -cne $before) { throw 'Invalid save must preserve the prior bundle.' }
  $encrypted = [IO.File]::ReadAllText($path)
  foreach ($key in $keys) {
    if ($encrypted.Contains($values[$key])) { throw 'Stored file contains a plaintext setting.' }
    [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key, $null, 'Process')
  }
  $acl = Get-Acl -LiteralPath $path
  if (-not $acl.AreAccessRulesProtected) { throw 'Private file inherited permissions.' }
  if (-not (Import-LocalAssistantStorage -Path $path)) { throw 'Saved configuration was not loaded.' }
  foreach ($key in $keys) { if ([Environment]::GetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key, 'Process') -cne $values[$key]) { throw 'Round trip differs.' } }
  [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_BUCKET','explicit-current','Process')
  if (Import-LocalAssistantStorage -Path $path) { throw 'Complete explicit process configuration must take precedence.' }
  if ($env:QIANTIE_ASSISTANT_ATTACHMENT_TOS_BUCKET -ne 'explicit-current') { throw 'Explicit configuration overwritten.' }
  [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_REGION',$null,'Process')
  $rejected = $false
  try { Import-LocalAssistantStorage -Path $path | Out-Null } catch { $rejected = $true }
  if (-not $rejected -or $env:QIANTIE_ASSISTANT_ATTACHMENT_TOS_BUCKET -ne 'explicit-current' -or $env:QIANTIE_ASSISTANT_ATTACHMENT_TOS_REGION) { throw 'Partial configuration must fail without mixing credentials.' }
  foreach ($key in $keys) { [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key,$null,'Process') }
  [IO.File]::WriteAllText($path,'not-valid-dpapi')
  $rejected = $false
  try { Import-LocalAssistantStorage -Path $path | Out-Null } catch { $rejected = $true }
  if (-not $rejected) { throw 'Corrupt encrypted configuration accepted.' }
  foreach ($key in $keys) { if ([Environment]::GetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key,'Process')) { throw 'Corrupt configuration partially published.' } }
  [IO.File]::Delete($path)
  if (Import-LocalAssistantStorage -Path $path) { throw 'Missing optional file should not load.' }
  $launcher = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'start-local-go.ps1'))
  if (-not $launcher.Contains('Import-LocalAssistantStorage')) { throw 'Normal startup does not import private storage.' }
  Write-Output 'PASS: encrypted round trip, protected ACL, explicit precedence, partial/corrupt rejection, optional missing file, normal launcher integration.'
} finally {
  foreach ($key in $keys) { [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key,$saved[$key],'Process') }
  if ([IO.File]::Exists($path)) { [IO.File]::Delete($path) }
  if ([IO.Directory]::Exists($root)) { [IO.Directory]::Delete($root) }
}
