package privatefs

import (
	"io"
	"math"
)

// ReadFile reads local state without following Windows reparse points. ACL
// repair is separate: callers can still read ordinary files if repair failed.
// Only os.ErrNotExist indicates that the caller can initialize missing state.
func ReadFile(path string) ([]byte, error) {
	return ReadFileLimit(path, math.MaxInt64)
}

// ReadFileLimit is like ReadFile but rejects files larger than maxBytes.
func ReadFileLimit(path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, errProtect
	}
	f, err := openRead(path)
	if err != nil {
		return nil, safeError(err)
	}
	defer f.Close()
	var r io.Reader = f
	if maxBytes < math.MaxInt64 {
		r = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil || int64(len(data)) > maxBytes {
		return nil, errProtect
	}
	return data, nil
}
