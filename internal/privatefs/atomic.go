package privatefs

import "errors"

// ErrFileChanged means a conditional write found different contents or presence.
var ErrFileChanged = errors.New("privatefs: destination changed")
