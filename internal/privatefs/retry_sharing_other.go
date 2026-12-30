//go:build !windows

package privatefs

// RetrySharing runs op once outside Windows.
func (b *RetryBudget) RetrySharing(op func() error) error {
	if err := b.err(); err != nil {
		return err
	}
	return b.safeError(op())
}
