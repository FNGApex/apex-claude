package shell

import (
	"fmt"
	"runtime"
	"strings"
	"time"
)

const terminalLockWait = 10 * time.Second // for the lock that ApexCode holds while it opens the terminal

const (
	terminalLockBusy    = "Another sign-in of this account is running. Try again when it has ended."
	terminalAccountGone = "This account no longer exists."
)

// terminalSignIn is a sign-in command for a terminal. The terminal's own process holds the lock file (see store.Lock)
// until the command has ended; if the window is closed, the OS drops the lock. ApexCode cannot hand its lock over, so
// the account can be removed in between: under the lock, the terminal looks for it in the registry again.
type terminalSignIn struct {
	lock, registry, dir, harness, account string

	cmd  string
	wait time.Duration
}

func (s terminalSignIn) script() string {
	tries := int(s.wait/(200*time.Millisecond)) + 1
	if runtime.GOOS == "windows" {
		// Lock takes the byte that store.Lock takes. The command does not inherit the file.
		return fmt.Sprintf(`$apexLock = $null
for ($i = 0; $i -lt %d -and -not $apexLock; $i++) {
  $f = $null
  try { $f = [IO.File]::Open(%s, 'OpenOrCreate', 'ReadWrite', 'ReadWrite'); $f.Lock(0, 1); $apexLock = $f }
  catch { if ($f) { $f.Dispose() }; Start-Sleep -Milliseconds 200 }
}
if ($apexLock) {
  try {
    $apexAccount = $null
    try {
      $dir = [IO.DirectoryInfo]::new(%s)
      if ($dir.Exists -and -not ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        $apexAccount = ([IO.File]::ReadAllText(%s) | ConvertFrom-Json).accounts | Where-Object { $_.harness -ceq %s -and $_.id -ceq %s }
      }
    } catch {}
    if ($apexAccount) {
      %s
    } else { Write-Host %s }
  } finally { $apexLock.Dispose() }
} else { Write-Host %s }`, tries, psQuote(s.lock), psQuote(s.dir), psQuote(s.registry), psQuote(s.harness), psQuote(s.account),
			s.cmd, psQuote(terminalAccountGone), psQuote(terminalLockBusy))
	}
	// macOS has no flock command, but Perl. The command does not inherit the file here either.
	perl := fmt.Sprintf(`my ($lock, $dir, $registry, $harness, $id, $cmd) = @ARGV; `+
		`open(my $f, ">>", $lock) or die "$!\n"; my $ok; `+
		`for (1..%d) { last if $ok = flock($f, LOCK_EX|LOCK_NB); select(undef, undef, undef, 0.2) } $ok or die "%s\n"; `+
		`my $known = -d $dir && !-l $dir && eval { open(my $r, "<", $registry) or die; local $/; `+
		`grep { $_->{harness} eq $harness && $_->{id} eq $id } @{decode_json(<$r>)->{accounts}} }; $known or die "%s\n"; `+
		`exit(system("/bin/sh", "-c", $cmd) >> 8)`, tries, terminalLockBusy, terminalAccountGone)
	args := []string{"perl", "-MFcntl=:flock", "-MJSON::PP", "-e"}
	for _, arg := range []string{perl, s.lock, s.dir, s.registry, s.harness, s.account, s.cmd} {
		args = append(args, shellQuote(arg))
	}
	return strings.Join(args, " ")
}
