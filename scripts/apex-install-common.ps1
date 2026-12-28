# Shared by install.ps1 and uninstall.ps1; apex-install-common.sh is the POSIX twin: keep flags,
# marks, the manifest and exit codes in step. Runs on Windows PowerShell 5.1 and PowerShell 7+.
# Supported integrations: t3 (T3 Code) and apexcode (ApexCode) ONLY — both multi-ACP frontends.
# Exit codes: 0 ok, 1 ownership or prerequisite conflict, 2 missing go, 64 usage error.

$ApexMark = '.apex-installed'

function Fail {
  param([int]$Code, [string]$Message)
  [Console]::Error.WriteLine("error: $Message")
  exit $Code
}
function Warn { param([string]$Message) [Console]::Error.WriteLine("warning: $Message") }

function Resolve-ApexContext {
  param([string]$Prefix, [string]$ConfigDir)
  $h = if ($env:USERPROFILE) { $env:USERPROFILE } else { $env:HOME }
  if (-not $h) { Fail 64 'USERPROFILE and HOME are not set' }
  if (-not $Prefix) { $Prefix = Join-Path (Join-Path $h '.local') 'bin' }
  if (-not $ConfigDir) { $ConfigDir = if ($env:CLAUDE_CONFIG_DIR) { $env:CLAUDE_CONFIG_DIR } else { Join-Path $h '.claude' } }
  $xdg = if ($env:XDG_CONFIG_HOME) { $env:XDG_CONFIG_HOME } else { Join-Path $h '.config' }
  $win = [IO.Path]::DirectorySeparatorChar -eq '\'
  [pscustomobject]@{
    Home      = $h
    Prefix    = $Prefix
    ConfigDir = $ConfigDir
    Manifest  = Join-Path (Join-Path $xdg 'apex') 'manifest'
    BinName   = if ($win) { 'apex.exe' } else { 'apex' }
  }
}

# ---- integrations (t3 and apexcode ONLY) ----

function Get-ApexIntegrationName {
  param([string]$Integration)
  if ($Integration -ceq 't3') { 'T3 Code (multi-ACP)' }
  elseif ($Integration -ceq 'apexcode') { 'ApexCode (multi-ACP)' }
  else { 'T3 Code + ApexCode (both multi-ACP frontends)' }
}

# Normalizes t3, apexcode, both, or comma lists (e.g. t3,apexcode -> both); rejects all other integrations.
function Resolve-ApexIntegration {
  param([string]$Raw)
  if (-not $Raw) { Fail 64 '-Integration needs one of: t3, apexcode, both' }
  $hasT3 = $false
  $hasAC = $false
  foreach ($tok in $Raw.Split(',')) {
    if (-not $tok) { Fail 64 "-Integration '$Raw' has an empty entry" }
    if ($tok -ceq 't3') { $hasT3 = $true }
    elseif ($tok -ceq 'apexcode') { $hasAC = $true }
    elseif ($tok -ceq 'both') { $hasT3 = $true; $hasAC = $true }
    else { Fail 64 "unknown integration '$tok' (supported: t3, apexcode, both)" }
  }
  if ($hasT3 -and $hasAC) { return 'both' }
  if ($hasAC) { return 'apexcode' }
  return 't3'
}

function Get-ApexConfSkills {
  param([string]$Name, [string]$Conf)
  foreach ($line in [IO.File]::ReadAllLines($Conf)) {
    if ($line.StartsWith("${Name}:")) { return $line.Substring($Name.Length + 1).Split(' ', [StringSplitOptions]::RemoveEmptyEntries) }
  }
}

function Get-ApexIntegrationSkills {
  param([string]$Integration, [string]$Conf)
  $names = if ($Integration -ceq 'both') { @('t3', 'apexcode') } else { @($Integration) }
  $out = New-Object System.Collections.ArrayList
  foreach ($n in $names) {
    foreach ($s in @(Get-ApexConfSkills $n $Conf)) { if (-not $out.Contains($s)) { [void]$out.Add($s) } }
  }
  $out.ToArray()
}

# Both T3 Code and ApexCode host ACP backends (agents, claude, codex, gemini), so global skills install into all 4 ACP roots.
function Get-ApexACPRoots {
  param($Ctx)
  $codex = if ($env:CODEX_HOME) { $env:CODEX_HOME } else { Join-Path $Ctx.Home '.codex' }
  $gemini = if ($env:GEMINI_CONFIG_DIR) { $env:GEMINI_CONFIG_DIR } else { Join-Path (Join-Path $Ctx.Home '.gemini') 'config' }
  @(
    (Join-Path (Join-Path $Ctx.Home '.agents') 'skills'),
    (Join-Path $Ctx.ConfigDir 'skills'),
    (Join-Path $codex 'skills'),
    (Join-Path $gemini 'skills')
  )
}

function Get-ApexTargets {
  param($Ctx, [string]$Integration)
  $seen = @{}
  $out = New-Object System.Collections.ArrayList
  foreach ($d in @(Get-ApexACPRoots $Ctx)) {
    $k = $d.TrimEnd('\', '/')
    if (-not $seen.ContainsKey($k)) {
      $seen[$k] = $true
      [void]$out.Add([pscustomobject]@{ Integration = $Integration; Dir = $d })
    }
  }
  $out.ToArray()
}

# ---- manifest and previous install ----

function Get-ApexPrev {
  param($Ctx)
  $p = [pscustomobject]@{ Integration = ''; Bin = ''; Config = ''; Rows = @() }
  $rows = New-Object System.Collections.ArrayList
  if (Test-Path -LiteralPath $Ctx.Manifest) {
    foreach ($line in [IO.File]::ReadAllLines($Ctx.Manifest)) {
      $f = $line.Split("`t")
      if ($f[0] -ceq 'integration') { $p.Integration = $f[1] }
      elseif ($f[0] -ceq 'bin') { $p.Bin = $f[1] }
      elseif ($f[0] -ceq 'config') { $p.Config = $f[1] }
      elseif (($f[0] -ceq 'skills') -and ($f.Count -ge 3)) { [void]$rows.Add([pscustomobject]@{ Integration = $f[1]; Dir = $f[2] }) }
    }
  }
  $p.Rows = $rows.ToArray()
  # Upgrade smoothly from v1 manifests whose skills rows carried 't3' or 'apexcode'.
  if (-not $p.Integration -and $p.Rows.Count -gt 0) {
    $vals = @($p.Rows | ForEach-Object { $_.Integration } | Where-Object { $_ -ceq 't3' -or $_ -ceq 'apexcode' -or $_ -ceq 'both' } | Select-Object -Unique)
    if ($vals.Count -gt 0) { $p.Integration = Resolve-ApexIntegration ($vals -join ',') }
  }
  $p
}

# ---- ownership marks ----

function Remove-ApexMarked {
  param([string]$Dir)
  if (-not $Dir -or -not (Test-Path -LiteralPath $Dir -PathType Container)) { return }
  foreach ($d in @(Get-ChildItem -LiteralPath $Dir -Directory)) {
    if (Test-Path -LiteralPath (Join-Path $d.FullName $ApexMark)) { Remove-Item -LiteralPath $d.FullName -Recurse -Force }
  }
}
