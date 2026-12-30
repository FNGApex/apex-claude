package shell

import "testing"

func makeWritableAccountDir(t *testing.T, path string) {
	t.Helper()
	installTestACLDir(t, path, "0x2")
}
