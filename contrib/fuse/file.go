package rsyncfuse

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"sync"
	"syscall"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

const (
	// windowSize is how much of what was just read a file keeps, so that reads which arrive a little out of order are still served by the stream they belong to.  The kernel reads ahead with several requests at once and nothing orders their arrival, so without this a parallel read of a file would keep starting it over.  Memory is up to twice this for each open file which has been read that far.
	windowSize = 1 << 20

	// pullSize is how much of the stream is asked for at once.
	pullSize = 128 << 10
)

// the window has to hold a whole pull, or the byte a read is waiting for could be dropped before it is copied, and the read would start the file over forever
const _ = uint(windowSize - pullSize)

// fileHandle is an open regular file.  The protocol only goes forward, so the file is one stream, and a read of the offset the stream is at costs nothing extra.  The kernel does not always ask in order, so the stream is read ahead to the offset asked for when that is further on, and a window of what was just read answers when it is a little behind.  Only a read which goes back past the window starts the file over, with a new connection and a transfer from the top.
type fileHandle struct {
	m    *mount
	path string
	size int64 // as listed when the file was opened: it may turn out a little longer, which an appended log often does

	mu  sync.Mutex
	f   fs.File // the stream, nil when there is none
	pos int64   // the offset of the next byte f will give
	win []byte  // the bytes just before pos, which is the most recent windowSize of them (and up to twice that, before the next trim)
	end bool    // f has given all of the file and been checked, so pos is its length
}

var (
	_ fusefs.FileReader   = (*fileHandle)(nil)
	_ fusefs.FileReleaser = (*fileHandle)(nil)
)

// newFileHandle opens the regular file name, which starts its transfer.
func newFileHandle(m *mount, name string) (*fileHandle, syscall.Errno) {
	f, err := m.fsys.Open(name)
	if err != nil {
		return nil, m.fail("open", name, err)
	}
	info, err := f.Stat()
	if err == nil && info.IsDir() {
		err = syscall.EISDIR
	} else if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		_ = f.Close() // only read from, so a failure to close says nothing which matters
		return nil, m.fail("open", name, err)
	}
	return &fileHandle{m: m, path: name, size: info.Size(), f: f}, 0
}

// Read gives the data at off.  Fewer bytes than asked for mean the end of the file.
//
// The checksum which covers a file arrives after its last byte, so the read which reaches the listed size goes on to the end of the stream to check it, and fails there when the data is not to be trusted.  What the kernel took from earlier reads of the file is then already in its caches, which a failure can only warn about, as [io.Reader] says for the same case.
func (h *fileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, err := h.read(dest, off)
	if err != nil {
		return nil, h.m.fail("read", h.path, err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// read fills dest from the file at off, as far as the file goes.
func (h *fileHandle) read(dest []byte, off int64) (int, error) {
	n := 0
	for n < len(dest) {
		at := off + int64(n)
		start := h.pos - int64(len(h.win))
		switch {
		case at >= start && at < h.pos:
			n += copy(dest[n:], h.win[at-start:])
		case at >= h.pos && h.end:
			return n, nil
		case at < start || h.f == nil:
			// behind what is kept, or the stream is gone: start the file over
			if err := h.restart(); err != nil {
				return n, err
			}
		default:
			if err := h.pull(); err != nil {
				return n, err
			}
		}
	}
	// the whole file is in, so the checksum is next
	for !h.end && h.f != nil && h.pos >= h.size {
		if err := h.pull(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// pull takes the next piece of the stream into the window.
func (h *fileHandle) pull() error {
	h.win = slices.Grow(h.win, pullSize)
	k, err := h.f.Read(h.win[len(h.win) : len(h.win)+pullSize])
	h.win = h.win[:len(h.win)+k]
	h.pos += int64(k)
	if len(h.win) >= 2*windowSize {
		h.win = h.win[:copy(h.win, h.win[len(h.win)-windowSize:])]
	}
	switch {
	case err == nil && k == 0:
		err = io.ErrNoProgress
	case err == nil:
		return nil
	case errors.Is(err, io.EOF):
		_ = h.f.Close() // only read from, so a failure to close says nothing which matters
		h.f, h.end = nil, true
		return nil
	}
	// whatever came before the failure is not to be trusted, so none of it is kept
	h.abandon()
	return err
}

// restart begins the file again, with a new connection.
func (h *fileHandle) restart() error {
	h.abandon()
	f, err := h.m.fsys.Open(h.path)
	if err != nil {
		return err
	}
	h.f = f
	return nil
}

// abandon lets go of the stream and everything read from it.
func (h *fileHandle) abandon() {
	if h.f != nil {
		_ = h.f.Close() // only read from, so a failure to close says nothing which matters
	}
	h.f, h.pos, h.win, h.end = nil, 0, nil, false
}

// Release closes the file, hanging up on the daemon if it was not read to its end.
func (h *fileHandle) Release(ctx context.Context) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.abandon()
	return 0
}
