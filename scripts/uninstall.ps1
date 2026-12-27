<#
.SYNOPSIS
  uninstall.ps1 -- remove what install.ps1 put on this machine.

.DESCRIPTION
  Windows counterpart to uninstall.sh. Only what apex owns goes: skill folders with the
  .apex-installed mark (across the manifest's directories and all four ACP skill roots),
  and the binary and manifest. Safe to run twice. Runs on Windows PowerShell 5.1 and 7+.

.PARAMETER Prefix
  Where apex.exe was installed. Default: ~/.local/bin (the manifest's recorded binary goes too).

.PARAMETER ConfigDir
  Claude ACP config root. Default: the manifest's, else $env:CLAUDE_CONFIG_DIR or ~/.claude.
#>
[CmdletBinding()]
param([string]$Prefix, [string]$ConfigDir, [Alias('NonInteractive')][switch]$Yes)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'apex-install-common.ps1')

$ctx = Resolve-ApexContext -Prefix $Prefix -ConfigDir $ConfigDir
$prev = Get-ApexPrev $ctx
if (-not $ConfigDir -and $prev.Config) {
  $ctx = Resolve-ApexContext -Prefix $Prefix -ConfigDir $prev.Config
  $prev = Get-ApexPrev $ctx
}

$dirs = @($prev.Rows | ForEach-Object { $_.Dir }) + @(Get-ApexACPRoots $ctx)
foreach ($d in $dirs) { Remove-ApexMarked $d }

if ($prev.Bin) { Remove-Item -LiteralPath $prev.Bin -Force -ErrorAction SilentlyContinue }
foreach ($n in 'apex.exe', 'apex') { Remove-Item -LiteralPath (Join-Path $ctx.Prefix $n) -Force -ErrorAction SilentlyContinue }
Remove-Item -LiteralPath $ctx.Manifest -Force -ErrorAction SilentlyContinue
$mdir = Split-Path $ctx.Manifest -Parent
if ((Test-Path -LiteralPath $mdir) -and (@(Get-ChildItem -LiteralPath $mdir -Force).Count -eq 0)) { Remove-Item -LiteralPath $mdir -Force }
Write-Host '[ok] apex removed. Restart your frontend.' -ForegroundColor Green
exit 0
