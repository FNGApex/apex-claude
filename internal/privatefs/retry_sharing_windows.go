package privatefs

import (
	"errors"
	"syscall"
)

// RetrySharing retries an operation only on a Win32 sharing violation.
// The operation must repeat its safety checks on every attempt. Like the
// other filesystem methods, this returns path-free errors.
func (b *RetryBudget) RetrySharing(op func() error) error {
	const sharingViolation = syscall.Errno(32)
	var retry backoff
	for {
		if err := b.err(); err != nil {
			return err
		}
		err := op()
		if !errors.Is(err, sharingViolation) {
			return b.safeError(err)
		}
		if err := retry.wait(b); err != nil {
			return err
		}
	}
}
