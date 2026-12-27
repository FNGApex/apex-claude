<#
.SYNOPSIS
  install.ps1 -- install apex and its multi-ACP skills for T3 Code and/or ApexCode.

.DESCRIPTION
  Windows counterpart to install.sh; same flags, prompts, manifest and exit codes. Runs on
  Windows PowerShell 5.1 and PowerShell 7+. Undo with scripts/uninstall.ps1.

  Only two multi-ACP frontend integrations are supported: t3 (T3 Code) and apexcode (ApexCode),
  or both. Without -Integration an interactive terminal is asked; otherwise the previous install's
  choice is kept, else t3.
  Exit: 0 ok, 1 ownership or prerequisite conflict, 2 missing go, 64 usage.

.PARAMETER Integration
  t3 (default; T3 Code multi-ACP), apexcode (ApexCode multi-ACP), or both (t3,apexcode).
  Alias: -Harness.

.PARAMETER Prefix
  Where apex.exe goes. Default: ~/.local/bin. Must be on PATH.

.PARAMETER ConfigDir
  Claude ACP config root for the Claude backend skill root. Default: $env:CLAUDE_CONFIG_DIR or ~/.claude.

.PARAMETER Custom
  Ask for each choice (alias -Interactive).

.PARAMETER Yes
  Never ask (alias -NonInteractive).

.PARAMETER Check
  Run preflight checks and exit, writing nothing.

.PARAMETER Bin
  Install this apex binary instead of building one with go.
#>
[CmdletBinding()]
param(
  [Alias('Harness')][string]$Integration,
  [string]$Prefix,
  [string]$ConfigDir,
  [Alias('Interactive')][switch]$Custom,
  [Alias('NonInteractive')][switch]$Yes,
  [switch]$Check,
  [string]$Bin
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'apex-install-common.ps1')
$repo = Split-Path $PSScriptRoot -Parent
$conf = Join-Path $PSScriptRoot 'workflows.conf'

$ctx = Resolve-ApexContext -Prefix $Prefix -ConfigDir $ConfigDir
if ((@(Get-ApexConfSkills 't3' $conf).Count -eq 0) -or (@(Get-ApexConfSkills 'apexcode' $conf).Count -eq 0)) {
  Fail 1 "$conf must list both t3 and apexcode skill sets"
}
if ($Integration) { $Integration = Resolve-ApexIntegration $Integration }

function Read-ApexLine {
  param([string]$Prompt)
  Write-Host $Prompt -NoNewline
  $l = [Console]::In.ReadLine()
  if ($null -eq $l) { '' } else { $l.Trim() }
}

$prev = Get-ApexPrev $ctx
$prompt = $false
if ($Yes.IsPresent) { $prompt = $false }
elseif ($Custom.IsPresent) { $prompt = $true }
elseif (-not $Integration -and -not [Console]::IsInputRedirected) { $prompt = $true }

$kept = $false
if (-not $Integration) {
  if ($prompt) {
    $def = '1'
    if ($prev.Integration -ceq 'apexcode') { $def = '2' } elseif ($prev.Integration -ceq 'both') { $def = '3' }
    Write-Host 'Multi-ACP Frontend Integration:'
    Write-Host "  1) $(Get-ApexIntegrationName 't3')"
    Write-Host "  2) $(Get-ApexIntegrationName 'apexcode')"
    Write-Host "  3) $(Get-ApexIntegrationName 'both')"
    $r = Read-ApexLine "Choose [$def]: "
    if (-not $r) { $r = $def }
    if ($r -ceq '1') { $Integration = 't3' }
    elseif ($r -ceq '2') { $Integration = 'apexcode' }
    elseif ($r -ceq '3') { $Integration = 'both' }
    else { $Integration = Resolve-ApexIntegration $r }
  } elseif ($prev.Integration) {
    $Integration = $prev.Integration; $kept = $true
  } else {
    $Integration = 't3'
  }
}
if ($kept) { Write-Host "keeping integration $Integration from previous install; pass -Integration t3|apexcode|both to change" }

$targets = @(Get-ApexTargets $ctx $Integration)
$skills = @(Get-ApexIntegrationSkills $Integration $conf)
$binDest = Join-Path $ctx.Prefix $ctx.BinName

if ($prompt) {
  Write-Host 'Will install:'
  Write-Host "  integration: $(Get-ApexIntegrationName $Integration) ($Integration)"
  Write-Host "  skills:      $($skills -join ' ')"
  foreach ($t in $targets) { Write-Host "  acp root:    $($t.Dir)" }
  Write-Host "  apex:        $binDest"
  if ((Read-ApexLine 'Proceed? [Y/n] ') -match '^(n|no)$') { Write-Host 'aborted; nothing written'; exit 1 }
}

# ---- preflight: every check, zero writes ----

if (-not $Bin -and -not (Get-Command go -ErrorAction SilentlyContinue)) { Fail 2 'go is not on PATH, so apex cannot be built; install Go or pass -Bin FILE' }
if ($Bin -and -not (Test-Path -LiteralPath $Bin -PathType Leaf)) { Fail 64 "-Bin $Bin is not a file" }
foreach ($n in 'apex', 'apex.exe') {
  $l = Join-Path (Join-Path $ctx.ConfigDir 'bin') $n
  if (Test-Path -LiteralPath $l) { Fail 1 "$l is a legacy Apex v0.3 install and shadows the new apex on PATH; remove it first" }
}
foreach ($s in $skills) {
  if (-not (Test-Path -LiteralPath (Join-Path (Join-Path (Join-Path $repo 'skills') $s) 'SKILL.md'))) { Fail 1 "skills/$s/SKILL.md is missing from $repo" }
}
foreach ($t in $targets) {
  foreach ($s in $skills) {
    $d = Join-Path $t.Dir $s
    if ((Test-Path -LiteralPath $d) -and -not (Test-Path -LiteralPath (Join-Path $d $ApexMark))) { Fail 1 "$d exists and was not installed by apex; move it first" }
  }
}
if ($Check.IsPresent) { Write-Host '[ok] preflight passed; nothing written'; exit 0 }

# ---- install ----

New-Item -ItemType Directory -Force -Path $ctx.Prefix | Out-Null
if ($Bin) { $src = $Bin }
else {
  Push-Location $repo
  $ErrorActionPreference = 'Continue'
  $oldGowork = $env:GOWORK
  $env:GOWORK = 'off'
  try {
    go build -trimpath -o "bin/$($ctx.BinName)" ./cmd/apex
    $rc = $LASTEXITCODE
  } finally { $env:GOWORK = $oldGowork; $ErrorActionPreference = 'Stop'; Pop-Location }
  if ($rc -ne 0) { Fail 1 "go build failed ($rc)" }
  $src = Join-Path (Join-Path $repo 'bin') $ctx.BinName
}
try {
  Copy-Item -LiteralPath $src -Destination $binDest -Force -ErrorAction Stop
} catch [System.IO.IOException] {
  # On Windows, a running `apex mcp serve` locks the target image; NTFS still allows atomic rename-swap.
  $oldDest = "$binDest.old"
  if (Test-Path -LiteralPath $oldDest) { Remove-Item -LiteralPath $oldDest -Force -ErrorAction SilentlyContinue }
  if (Test-Path -LiteralPath $oldDest) { $oldDest = "$binDest.$(Get-Date -Format 'yyyyMMddHHmmss').old" }
  Move-Item -LiteralPath $binDest -Destination $oldDest -Force
  Copy-Item -LiteralPath $src -Destination $binDest -Force
  Remove-Item -LiteralPath $oldDest -Force -ErrorAction SilentlyContinue
}
if ($prev.Bin -and ($prev.Bin -ine $binDest) -and (Test-Path -LiteralPath $prev.Bin)) { Remove-Item -LiteralPath $prev.Bin -Force }

# Sweep previous and current marked skill dirs so switching or removing old skills leaves nothing stale.
foreach ($r in $prev.Rows) { Remove-ApexMarked $r.Dir }
foreach ($t in $targets) { Remove-ApexMarked $t.Dir }
$enc = New-Object System.Text.UTF8Encoding($false)
foreach ($t in $targets) {
  New-Item -ItemType Directory -Force -Path $t.Dir | Out-Null
  foreach ($s in $skills) {
    $d = Join-Path $t.Dir $s
    Copy-Item -LiteralPath (Join-Path (Join-Path $repo 'skills') $s) -Destination $d -Recurse
    [IO.File]::WriteAllBytes((Join-Path $d $ApexMark), (New-Object byte[] 0))
  }
}

# Manifest v2: LF lines, UTF-8 without BOM, atomic rename.
$lines = @("version`t2", "integration`t$Integration", "bin`t$binDest", "config`t$($ctx.ConfigDir)")
foreach ($t in $targets) { $lines += "skills`t$($t.Integration)`t$($t.Dir)" }
New-Item -ItemType Directory -Force -Path (Split-Path $ctx.Manifest -Parent) | Out-Null
$tmp = "$($ctx.Manifest).tmp.$PID"
[IO.File]::WriteAllText($tmp, (($lines -join "`n") + "`n"), $enc)
Move-Item -LiteralPath $tmp -Destination $ctx.Manifest -Force

$norm = $ctx.Prefix.TrimEnd('\', '/')
$onPath = $env:PATH.Split([IO.Path]::PathSeparator) | Where-Object { $_ -and ($_.TrimEnd('\', '/') -ieq $norm) }
if (-not $onPath) { Warn "$($ctx.Prefix) is not on PATH; every skill calls a bare apex" }
Write-Host "[ok] apex -> $($ctx.Prefix); integration $Integration ($($skills.Count) skills) -> $(($targets | ForEach-Object { $_.Dir }) -join ' '). Restart your frontend." -ForegroundColor Green
exit 0
