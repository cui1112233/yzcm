# Windows current-user DPAPI. Only encrypted settings are persisted; never echo them.
function Get-LocalAssistantStoragePath {
  Join-Path (Split-Path -Parent $PSScriptRoot) '.local-review/private/assistant-attachment-tos.dpapi'
}

function Assert-LocalAssistantStorageValues {
  param([System.Collections.IDictionary]$Values)
  $keys = @('ENDPOINT','REGION','BUCKET','ACCESS_KEY_ID','SECRET_ACCESS_KEY')
  if ($null -eq $Values -or $Values.Count -ne $keys.Count) { throw 'Private attachment storage requires exactly five settings.' }
  foreach ($key in $keys) {
    if (-not $Values.Contains($key) -or $Values[$key] -isnot [string] -or [string]::IsNullOrWhiteSpace($Values[$key])) {
      throw 'Private attachment storage configuration is incomplete.'
    }
  }
}

function Save-LocalAssistantStorage {
  param([System.Collections.IDictionary]$Values, [string]$Path = (Get-LocalAssistantStoragePath))
  Assert-LocalAssistantStorageValues -Values $Values
  $Path = [IO.Path]::GetFullPath($Path)
  $directory = [IO.Path]::GetDirectoryName($Path)
  [IO.Directory]::CreateDirectory($directory) | Out-Null
  $secure = ConvertTo-SecureString ($Values | ConvertTo-Json -Compress) -AsPlainText -Force -ErrorAction Stop
  try { $encrypted = ConvertFrom-SecureString $secure -ErrorAction Stop } finally { $secure.Dispose() }
  $temporary = Join-Path $directory ([IO.Path]::GetRandomFileName())
  try {
    [IO.File]::WriteAllText($temporary, $encrypted, [Text.Encoding]::ASCII)
    $acl = New-Object Security.AccessControl.FileSecurity
    $acl.SetAccessRuleProtection($true, $false)
    $owner = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $acl.SetOwner($owner)
    foreach ($sid in @($owner, (New-Object Security.Principal.SecurityIdentifier('S-1-5-18')))) {
      $rule = New-Object Security.AccessControl.FileSystemAccessRule($sid, 'FullControl', 'Allow')
      $acl.AddAccessRule($rule)
    }
    Set-Acl -LiteralPath $temporary -AclObject $acl -ErrorAction Stop
    # Replace atomically so an interrupted write cannot destroy the prior bundle.
    if ([IO.File]::Exists($Path)) { [IO.File]::Replace($temporary, $Path, $null) }
    else { [IO.File]::Move($temporary, $Path) }
  } finally {
    if ([IO.File]::Exists($temporary)) { [IO.File]::Delete($temporary) }
  }
}

function Import-LocalAssistantStorage {
  param([string]$Path = (Get-LocalAssistantStoragePath))
  $keys = @('ENDPOINT','REGION','BUCKET','ACCESS_KEY_ID','SECRET_ACCESS_KEY')
  $present = @($keys | Where-Object { -not [string]::IsNullOrWhiteSpace([Environment]::GetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $_, 'Process')) }).Count
  if ($present -eq $keys.Count) { return $false }
  if ($present -gt 0) { throw 'Partial explicit attachment storage configuration; refusing to mix stored credentials.' }
  if (-not [IO.File]::Exists($Path)) { return $false }
  $secure = $null
  $pointer = [IntPtr]::Zero
  try {
    $secure = ConvertTo-SecureString ([IO.File]::ReadAllText($Path)) -ErrorAction Stop
    $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure)
    $parsed = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer) | ConvertFrom-Json -ErrorAction Stop
    $values = @{}
    foreach ($property in $parsed.PSObject.Properties) { $values[$property.Name] = $property.Value }
    Assert-LocalAssistantStorageValues -Values $values
  } catch {
    throw 'Unable to load encrypted private attachment storage for this Windows account; no settings were applied.'
  } finally {
    if ($pointer -ne [IntPtr]::Zero) { [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer) }
    if ($null -ne $secure) { $secure.Dispose() }
  }
  foreach ($key in $keys) { [Environment]::SetEnvironmentVariable('QIANTIE_ASSISTANT_ATTACHMENT_TOS_' + $key, $values[$key], 'Process') }
  return $true
}
