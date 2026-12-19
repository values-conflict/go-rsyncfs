package rsyncfuse

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"strings"
	"syscall"
	"testing"

	"github.com/values-conflict/go-rsyncfs"
)

func TestToErrno(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"success", nil, 0},
		{"not found", &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}, syscall.ENOENT},
		{"an errno is kept", &fs.PathError{Op: "readdir", Path: "x", Err: syscall.ENOTDIR}, syscall.ENOTDIR},
		{"a loop of links", &fs.PathError{Op: "open", Path: "x", Err: syscall.ELOOP}, syscall.ELOOP},
		{"not allowed", fmt.Errorf("daemon said: %w", fs.ErrPermission), syscall.EACCES},
		{"invalid", &fs.PathError{Op: "open", Path: "x", Err: fs.ErrInvalid}, syscall.EINVAL},
		{"an incomplete list", &fs.PathError{Op: "readdir", Path: "x", Err: rsyncfs.ErrIncompleteList}, syscall.EIO},
		{"not found, in an incomplete list", errors.Join(fs.ErrNotExist, rsyncfs.ErrIncompleteList), syscall.EIO},
		{"a truncated stream", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), syscall.EIO},
		{"anything else", errors.New("checksum mismatch"), syscall.EIO},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toErrno(tt.err); got != tt.want {
				t.Errorf("toErrno(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// the cause of an error which the application will only see as EIO is the one thing which is logged
func TestFailLogsOnlyWhatIsOtherwiseLost(t *testing.T) {
	var buf bytes.Buffer
	m := &mount{logger: log.New(&buf, "", 0)}

	if got := m.fail("lookup", "gone", fs.ErrNotExist); got != syscall.ENOENT || buf.Len() != 0 {
		t.Errorf("a missing file: got %v, logged %q", got, &buf)
	}
	if got := m.fail("read", "bad", errors.New("checksum mismatch")); got != syscall.EIO {
		t.Errorf("got %v, want EIO", got)
	}
	if got := buf.String(); !strings.Contains(got, `read "bad": checksum mismatch`) {
		t.Errorf("logged %q", got)
	}

	// no logger is not a panic
	if got := (&mount{}).fail("read", "bad", errors.New("x")); got != syscall.EIO {
		t.Errorf("got %v, want EIO", got)
	}
}
