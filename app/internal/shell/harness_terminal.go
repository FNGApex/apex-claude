package shell

import (
	"fmt"
	"runtime"
	"time"
)

const terminalLockWait = 10 * time.Second // for the lock that ApexCode holds while it opens the terminal

const terminalLockBusy = "Another sign-in of this account is running. Try again when it has ended."

// lockedTerminalCommand wraps a command for a terminal, so that the terminal's own process holds the lock file (see
// store.Lock) until the command has ended. If the window is closed, the OS drops the lock.
func lockedTerminalCommand(lockPath, cmd string, wait time.Duration) string {
	tries := int(wait/(200*time.Millisecond)) + 1
	if runtime.GOOS == "windows" {
		// The byte that store.Lock locks. The command does not inherit the file.
		return fmt.Sprintf(`$apexLock = $null
for ($i = 0; $i -lt %d -and -not $apexLock; $i++) {
  $f = $null
  try { $f = [IO.File]::Open(%s, 'OpenOrCreate', 'ReadWrite', 'ReadWrite'); $f.Lock(0, 1); $apexLock = $f }
  catch { if ($f) { $f.Dispose() }; Start-Sleep -Milliseconds 200 }
}
if ($apexLock) {
  try {
    %s
  } finally { $apexLock.Dispose() }
} else { Write-Host %s }`, tries, psQuote(lockPath), cmd, psQuote(terminalLockBusy))
	}
	// macOS has no flock command, but Perl. The command does not inherit the file here either.
	return fmt.Sprintf(`perl -MFcntl=:flock -e %s %s %s`,
		shellQuote(fmt.Sprintf(`open(my $f, ">>", shift) or die "$!\n"; my $ok; for (1..%d) { last if $ok = flock($f, LOCK_EX|LOCK_NB); select(undef, undef, undef, 0.2) } $ok or die "%s\n"; exit(system("/bin/sh", "-c", shift) >> 8)`,
			tries, terminalLockBusy)),
		shellQuote(lockPath), shellQuote(cmd))
}
