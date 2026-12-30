//go:build !windows

package privatefs

import "os"

func openRead(path string) (*os.File, error) {
	return os.Open(path)
}
