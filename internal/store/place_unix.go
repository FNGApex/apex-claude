//go:build !windows

package store

func isTransientPlaceErr(error) bool { return false }
