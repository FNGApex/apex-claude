#Requires -Version 7.3

<#
.SYNOPSIS
Runs this checkout's Go tests on Linux under WSL2, from Windows PowerShell.

.DESCRIPTION
Runs `go test` inside a WSL distro against the working tree as it is on disk (uncommitted changes included), with no
cross-compiling and no Git Bash path mangling. WSL translates the Windows directory itself (wsl.exe --cd), and every
value reaches Linux as its own argument, so regexes and paths need no extra quoting.

Needs PowerShell 7.3 or newer (pwsh). Go must be installed inside the distro. It is looked up on the login-shell PATH, then in the usual install
directories. The script exits with `go test`'s own exit code, or 127 when wsl.exe or Go is missing.

The tree is read through /mnt/<drive>, so it is slower than a native Linux checkout. In a linked git worktree, Linux
git cannot follow the Windows path in the .git file, so tests that run git against the checkout itself can fail there.

.PARAMETER Packages
Package patterns, as a PowerShell array or one comma-separated string. Default: ./...

.PARAMETER Module
Which module to test: root (the apex CLI) or app (ApexCode, in app/). Package patterns are relative to it.

.PARAMETER Count
go test -count. Default 1, which bypasses the test cache.

.PARAMETER Run
go test -run regex.

.PARAMETER Race
Adds -race (needs gcc inside the distro).

.PARAMETER VerboseTest
Adds go test -v.

.PARAMETER ExtraArgs
More go test flags, one per array element, e.g. -ExtraArgs '-short','-failfast'. Passing several needs a PowerShell
session or `pwsh -Command`; `pwsh -File` cannot pass an array here.

.PARAMETER Distro
WSL distro name (see `wsl.exe -l -v`). Default: the default distro.

.PARAMETER GoWorkOff
Sets GOWORK=off. On by default for the root module, off for app, which needs the go.work workspace.
Override with -GoWorkOff or -GoWorkOff:$false.

.EXAMPLE
pwsh -NoProfile -File scripts/test-linux-wsl.ps1 -Packages ./internal/lease

.EXAMPLE
pwsh -NoProfile -File scripts/test-linux-wsl.ps1 -Packages ./internal/swarm,./internal/lease -Run 'Lease|Swarm' -VerboseTest

.EXAMPLE
./scripts/test-linux-wsl.ps1 -Module app -Packages ./internal/swarmd -Race -Distro Ubuntu
#>
[CmdletBinding()]
param(
    [string[]] $Packages = @('./...'),
    [ValidateSet('root', 'app')] [string] $Module = 'root',
    [ValidateRange(1, [int]::MaxValue)] [int] $Count = 1,
    [string] $Run,
    [switch] $Race,
    [switch] $VerboseTest,
    [string[]] $ExtraArgs = @(),
    [string] $Distro,
    [switch] $GoWorkOff
)

$ErrorActionPreference = 'Stop'
# A failing test run is an exit code to hand back, not a PowerShell error.
$PSNativeCommandUseErrorActionPreference = $false

if (-not (Get-Command wsl.exe -CommandType Application -ErrorAction SilentlyContinue)) {
    [Console]::Error.WriteLine('test-linux-wsl: wsl.exe not found; install WSL2 with `wsl --install`.')
    exit 127
}

# `pwsh -File` delivers "a,b" as one string; a PowerShell session delivers an array. Accept both.
$packageList = @($Packages | ForEach-Object { $_ -split ',' } | ForEach-Object { $_.Trim() -replace '\\', '/' } | Where-Object { $_ })
if ($packageList.Count -eq 0) { $packageList = @('./...') }

$moduleDir = Split-Path -Parent $PSScriptRoot
if ($Module -eq 'app') { $moduleDir = Join-Path $moduleDir 'app' }

$workOff = if ($PSBoundParameters.ContainsKey('GoWorkOff')) { $GoWorkOff.IsPresent } else { $Module -eq 'root' }

$goArgs = @('test', "-count=$Count")
if ($Run) { $goArgs += @('-run', $Run) }
if ($Race) { $goArgs += '-race' }
if ($VerboseTest) { $goArgs += '-v' }
$goArgs += $ExtraArgs
$goArgs += $packageList

# $1 is the GOWORK switch; the rest is the go command line.
$bash = @'
if ! command -v go >/dev/null 2>&1; then
  for d in /usr/local/go/bin "$HOME/go/bin" "$HOME/.local/go/bin" "$HOME/.local/bin" /usr/lib/go/bin /snap/bin; do
    if [ -x "$d/go" ]; then PATH="$d:$PATH"; break; fi
  done
fi
if ! command -v go >/dev/null 2>&1; then
  echo "test-linux-wsl: go not found inside WSL; install Go in the distro (https://go.dev/doc/install)." >&2
  exit 127
fi
if [ "$1" = off ]; then export GOWORK=off; fi
shift
echo "test-linux-wsl: $(go version) in $PWD (GOWORK=${GOWORK:-default})" >&2
echo "test-linux-wsl: go $*" >&2
exec go "$@"
'@ -replace "`r", ''

$wslArgs = @()
if ($Distro) { $wslArgs += @('--distribution', $Distro) }
$workSwitch = if ($workOff) { 'off' } else { 'default' }
$wslArgs += @('--cd', $moduleDir, '--exec', 'bash', '-lc', $bash, 'test-linux-wsl', $workSwitch)
$wslArgs += $goArgs

# wsl.exe writes its own errors (unknown distro, bad directory) as UTF-16 unless told otherwise.
$env:WSL_UTF8 = '1'
$PSNativeCommandArgumentPassing = 'Standard'
& wsl.exe @wslArgs
exit $LASTEXITCODE
