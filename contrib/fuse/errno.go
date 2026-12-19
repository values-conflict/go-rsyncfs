package rsyncfuse

import (
	"errors"
	"io/fs"
	"syscall"

	"github.com/values-conflict/go-rsyncfs"
)

// toErrno is what the kernel is told of err, which is all it can be told: an [syscall.Errno] anywhere in the chain is kept, then the [io/fs] sentinels are matched, and anything else is an I/O error.
//
// A name which the daemon could not find is "no such file" even when the daemon also reported I/O errors, since one of protocol 30 or older does for every name which is not there, and a kernel asks about names which are not there all day.  What that gets wrong is a name inside a directory which the daemon could not read, which is told as missing where a filesystem of its own would say it was not allowed.  A listing is the other way, see [listErrno].
func toErrno(err error) syscall.Errno {
	var errno syscall.Errno
	switch {
	case err == nil:
		return 0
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

// listErrno is [toErrno] for the listing of a directory, where a list which came up short is an I/O error whatever else was said of it: the directory is there, and a name which is missing from it may only be one the daemon failed to see, so "no such file" would be a claim nobody has checked.
func listErrno(err error) syscall.Errno {
	if errors.Is(err, rsyncfs.ErrIncompleteList) {
		return syscall.EIO
	}
	return toErrno(err)
}

// fail is what to answer the kernel with when err ends the operation op on the named file.  An error which can only be reported as an I/O error is logged with its cause, since the application will see no more than "input/output error".
func (m *mount) fail(op, name string, err error) syscall.Errno {
	return m.report(op, name, err, toErrno(err))
}

// failList is [mount.fail] for the listing of a directory.
func (m *mount) failList(op, name string, err error) syscall.Errno {
	return m.report(op, name, err, listErrno(err))
}

func (m *mount) report(op, name string, err error, errno syscall.Errno) syscall.Errno {
	if errno == syscall.EIO && m.logger != nil {
		m.logger.Printf("%s %q: %v", op, name, err)
	}
	return errno
}
