package rsyncfuse

import (
	"errors"
	"io/fs"
	"syscall"

	"github.com/values-conflict/go-rsyncfs"
)

// toErrno is what the kernel is told of err, which is all it can be told: an [syscall.Errno] anywhere in the chain is kept, then the [io/fs] sentinels are matched, and anything else is an I/O error.
func toErrno(err error) syscall.Errno {
	var errno syscall.Errno
	switch {
	case err == nil:
		return 0
	case errors.Is(err, rsyncfs.ErrIncompleteList):
		// the daemon could not read everything, so a name which seems to be missing may only be one it failed to list, and "no such file" would be a claim nobody has checked
		return syscall.EIO
	case errors.As(err, &errno):
		return errno
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, fs.ErrPermission):
		return syscall.EACCES
	case errors.Is(err, fs.ErrInvalid):
		return syscall.EINVAL
	}
	return syscall.EIO
}

// fail is what to answer the kernel with when err ends the operation op on the named file.  An error which can only be reported as an I/O error is logged with its cause, since the application will see no more than "input/output error".
func (m *mount) fail(op, name string, err error) syscall.Errno {
	errno := toErrno(err)
	if errno == syscall.EIO && m.logger != nil {
		m.logger.Printf("%s %q: %v", op, name, err)
	}
	return errno
}
