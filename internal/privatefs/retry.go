package privatefs

import (
	"context"
	"time"
)

// RetryBudget shares Windows sharing-conflict waits across one operation.
// Reuse the pointer sequentially, never concurrently. Exhaustion disables
// further waits, not first attempts (including rollback and safe siblings).
type RetryBudget struct {
	ctx       context.Context
	remaining time.Duration
	perEntry  time.Duration
}

// NewRetryBudget allows up to two seconds of waiting across all steps.
func NewRetryBudget(ctx context.Context) *RetryBudget {
	return &RetryBudget{ctx: ctx, remaining: 2 * time.Second, perEntry: 2 * time.Second}
}

// NewRepairBudget caps each busy startup entry or ancestor at 50 ms.
// Only retry waits consume the shared allowance, regardless of tree size.
func NewRepairBudget(ctx context.Context) *RetryBudget {
	b := NewRetryBudget(ctx)
	b.perEntry = 50 * time.Millisecond
	return b
}

func shortBudget() *RetryBudget {
	return &RetryBudget{remaining: 20 * time.Millisecond, perEntry: 20 * time.Millisecond}
}

func (b *RetryBudget) err() error {
	if b == nil || b.ctx == nil {
		return nil
	}
	return b.ctx.Err()
}

// Preserve cancellation without masking a completed write or exposing a path.
func (b *RetryBudget) safeError(err error) error {
	if err != nil {
		if cancel := b.err(); cancel != nil {
			return cancel
		}
	}
	return safeError(err)
}

// MkdirAll creates missing directories and protects the final directory on Windows.
func MkdirAll(path string) error { return shortBudget().MkdirAll(path) }

// Protect replaces the DACL of one existing Windows file or directory.
func Protect(path string) error { return shortBudget().Protect(path) }

// ProtectFile is like Protect but rejects directories on Windows.
func ProtectFile(path string) error { return shortBudget().ProtectFile(path) }

// ProtectTree repairs Windows entries independently, continuing through siblings
// on failure. The policy receives "." for the root and relative paths below it.
// A nil policy makes everything private.
func ProtectTree(path string, policy func(string) Mode) error {
	return shortBudget().ProtectTree(path, policy)
}

// ProtectMatchingFiles repairs selected direct children on Windows.
func ProtectMatchingFiles(dir string, match func(string) bool) error {
	return shortBudget().ProtectMatchingFiles(dir, match)
}

// WriteFileAtomic syncs a private temporary file and replaces path.
func WriteFileAtomic(path string, data []byte) error {
	return WriteFileAtomicContext(context.Background(), path, data)
}

// WriteFileAtomicContext allows cancellation while waiting for sharing conflicts.
func WriteFileAtomicContext(ctx context.Context, path string, data []byte) error {
	return NewRetryBudget(ctx).WriteFileAtomic(path, data)
}

// WritePrivateFileAtomic requires an existing dedicated parent and protects it
// on Windows. Never use it for shared application roots.
func WritePrivateFileAtomic(path string, data []byte) error {
	const limit = 300 * time.Millisecond
	b := &RetryBudget{remaining: limit, perEntry: limit}
	return b.WritePrivateFileAtomic(path, data)
}
