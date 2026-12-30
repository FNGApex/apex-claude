//go:build !windows

package main

import (
	"log"
	"os"
	"path/filepath"

	"apex/internal/privatefs"
)

func prepareCEFCache(stateDir string, _ *privatefs.RetryBudget) (string, func()) {
	path := filepath.Join(stateDir, "cef-cache")
	if err := os.MkdirAll(path, 0700); err != nil {
		log.Print("apexcode: could not create the CEF cache")
	} else if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path, func() {}
}

func cefProfilePath(_, path string) string {
	if err := os.MkdirAll(path, 0700); err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}
