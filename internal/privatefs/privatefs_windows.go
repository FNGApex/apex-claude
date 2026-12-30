package privatefs

import (
	"os"
	"path/filepath"
	"syscall"
)

// Protect replaces the DACL of one existing local file or directory.
func (b *RetryBudget) Protect(path string) error {
	return b.protect(path, nil, false, nil)
}

// ProtectTree repairs each existing entry independently, continuing through
// siblings on error. The policy receives "." for the root and filepath-relative
// names below it. A nil policy makes everything private.
func (b *RetryBudget) ProtectTree(path string, policy func(rel string) Mode) error {
	return b.protect(path, policy, true, nil)
}

// ProtectTreeWithInspection calls inspect before replacing each DACL. The
// handle is borrowed only for the call, or zero for an inaccessible entry.
func (b *RetryBudget) ProtectTreeWithInspection(path string, policy func(string) Mode, inspect func(rel string, h syscall.Handle, dir bool)) error {
	return b.protect(path, policy, true, inspect)
}

type inspectEntry func(rel string, h syscall.Handle, dir bool)

func (b *RetryBudget) protect(path string, policy func(string) Mode, recurse bool, inspect inspectEntry) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	return p.budget.withParent(path, false, func(parent syscall.Handle, name string) error {
		return p.walkInspected(parent, name, ".", policy, recurse, false, inspect)
	})
}

func (p *permissions) walk(parent syscall.Handle, name, rel string, policy func(string) Mode, recurse, parentRead bool) error {
	return p.walkInspected(parent, name, rel, policy, recurse, parentRead, nil)
}

func (p *permissions) walkInspected(parent syscall.Handle, name, rel string, policy func(string) Mode, recurse, parentRead bool, inspect inspectEntry) error {
	mode := Private
	if policy != nil {
		mode = policy(rel)
	}
	if mode == SkipTree {
		return nil
	}
	h, dir, err := p.budget.openAt(parent, name, repairAccess, fileOpen, 0, nil)
	if err != nil {
		if inspect != nil && err != os.ErrNotExist {
			inspect(rel, 0, false)
		}
		return err
	}
	f := os.NewFile(uintptr(h), name)
	defer f.Close()
	if inspect != nil {
		inspect(rel, h, dir)
	}
	read := mode == SandboxRead && (dir || parentRead)
	d, result := p.descriptor(dir, read)
	if result != nil {
		// A failed group lookup must not leave a broad DACL in place.
		read = false
		d, err = p.descriptor(dir, false)
		if err != nil {
			return errProtect
		}
	}
	if d.apply(h, p.user) != nil {
		result = errProtect
	}
	if recurse && dir {
		names, err := f.Readdirnames(-1)
		if err != nil {
			result = errProtect
		}
		for _, child := range names {
			if err := p.budget.err(); err != nil {
				return err
			}
			if p.walkInspected(h, child, filepath.Join(rel, child), policy, true, read, inspect) != nil {
				result = errProtect
			}
		}
	}
	if err := p.budget.err(); err != nil {
		return err
	}
	return result
}

// MkdirAll creates missing directories and protects only the final directory.
// Existing ancestors keep their permissions.
func (b *RetryBudget) MkdirAll(path string) error {
	p, err := b.newPermissions()
	if err != nil {
		return err
	}
	d, err := p.descriptor(true, false)
	if err != nil {
		return err
	}
	return p.budget.withParent(path, true, func(parent syscall.Handle, name string) error {
		h, _, err := p.budget.openAt(parent, name, repairAccess, fileOpenIf, fileDirectory, d)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(h)
		return d.apply(h, p.user)
	})
}

// CreateTemp creates an exclusive read/write file with a protected DACL at
// creation. Verify that the filesystem honored it before exposing the handle.
func CreateTemp(dir, pattern string) (*os.File, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	return createTemp(dir, pattern, false)
}

// CreatePrivateTemp also protects the directory used for creation. Only use
// this for dedicated private directories, never shared application roots.
func CreatePrivateTemp(dir, pattern string) (*os.File, error) {
	return createTemp(dir, pattern, true)
}

func createTemp(dir, pattern string, private bool) (*os.File, error) {
	p, err := newPermissions()
	if err != nil {
		return nil, err
	}
	var file *os.File
	err = p.withTempDir(dir, private, func(root syscall.Handle) error {
		var createErr error
		file, createErr = p.createTempAt(root, dir, pattern, 0)
		return createErr
	})
	return file, err
}

func (p *permissions) withTempDir(dir string, private bool, fn func(syscall.Handle) error) error {
	return p.budget.withParent(dir, false, func(parent syscall.Handle, name string) error {
		var access uint32
		if private {
			access = repairAccess
		}
		root, _, err := p.budget.openAt(parent, name, access, fileOpen, fileDirectory, nil)
		if err != nil {
			return err
		}
		defer syscall.CloseHandle(root)
		if private {
			parentACL, err := p.descriptor(true, false)
			if err != nil || parentACL.apply(root, p.user) != nil {
				return errProtect
			}
		}
		return fn(root)
	})
}

func (p *permissions) createTempAt(root syscall.Handle, dir, pattern string, extraAccess uint32) (*os.File, error) {
	d, err := p.descriptor(false, false)
	if err != nil {
		return nil, err
	}
	for range 100 {
		leaf := tempName(pattern)
		h, _, err := p.budget.openAt(root, leaf, syscall.GENERIC_READ|syscall.GENERIC_WRITE|extraAccess, fileCreate, fileNonDirectory, d)
		if err == os.ErrExist {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := d.verify(h, p.user); err != nil {
			if extraAccess&deleteAccess != 0 {
				discardTemp(h)
			}
			syscall.CloseHandle(h)
			return nil, err
		}
		return os.NewFile(uintptr(h), filepath.Join(dir, leaf)), nil
	}
	return nil, errProtect
}
