//go:build !windows

package shell

import "apex/internal/privatefs"

func repairAccountTree(*privatefs.RetryBudget, string) error { return nil }
