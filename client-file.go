package rsyncfs

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"syscall"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// fileInfo implements [fs.FileInfo].
type fileInfo struct {
	name    string
	mode    fs.FileMode
	size    int64
	modTime time.Time
	entry   *protocol.FlistEntry // nil for the names root mode makes up
}

func (i *fileInfo) Name() string       { return i.name }
func (i *fileInfo) Size() int64        { return i.size }
func (i *fileInfo) Mode() fs.FileMode  { return i.mode }
func (i *fileInfo) ModTime() time.Time { return i.modTime }
func (i *fileInfo) IsDir() bool        { return i.mode.IsDir() }

// Sys returns the [*protocol.FlistEntry] the daemon sent, which carries what io/fs has no room for (ownership, device numbers, hard links, etc), or nil.  What it says of hard links depends on the protocol version in use: from 30 [protocol.FlistEntry.Hlinked] means that the file has other names, and [protocol.FlistEntry.HlinkNdx] is only a position in the daemon's list; below 30 the device and inode numbers are the daemon's own, so names of one file have the same pair (see [protocol.FlistEntry]).
func (i *fileInfo) Sys() any {
	if i.entry == nil {
		return nil
	}
	return i.entry
}

// entryInfo describes a file list entry under the given name.  A symlink's size is the length of its target.
func entryInfo(name string, e *protocol.FlistEntry) *fileInfo {
	size := e.Size
	if wireModeIsSymlink(e.Mode) {
		size = int64(len(e.LinkTarget))
	}
	return &fileInfo{
		name:    name,
		mode:    wireModeToFS(e.Mode),
		size:    size,
		modTime: time.Unix(e.Mtime, int64(e.ModNsec)),
		entry:   e,
	}
}

// wireModeIsDir reports whether a raw wire mode is a directory.
func wireModeIsDir(mode uint32) bool { return mode&0o170000 == 0o040000 }

// wireModeIsSymlink reports whether a raw wire mode is a symlink.
func wireModeIsSymlink(mode uint32) bool { return mode&0o170000 == 0o120000 }

// wireModeToFS converts a raw wire mode to an [fs.FileMode].
func wireModeToFS(mode uint32) fs.FileMode {
	m := fs.FileMode(mode).Perm()
	if mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	switch mode & 0o170000 {
	case 0o040000: // S_IFDIR
		m |= fs.ModeDir
	case 0o120000: // S_IFLNK
		m |= fs.ModeSymlink
	case 0o020000: // S_IFCHR
		m |= fs.ModeDevice | fs.ModeCharDevice
	case 0o060000: // S_IFBLK
		m |= fs.ModeDevice
	case 0o010000: // S_IFIFO
		m |= fs.ModeNamedPipe
	case 0o140000: // S_IFSOCK
		m |= fs.ModeSocket
	case 0o150000, 0o160000: // a Solaris door, or an event port or BSD whiteout: no type of io/fs
		m |= fs.ModeIrregular
	}
	return m
}

// file is an open regular file, whose data streams from its connection.
type file struct {
	info    *fileInfo
	path    string
	session *session // nil once the connection is finished with
	delta   *protocol.DeltaReader
	sum     hash.Hash
	pending []byte // received but not yet read
	got     int64  // the bytes received so far
	err     error  // why nothing more will arrive: io.EOF once the data has been verified
}

// maxGrowth is how much more than its listed size a file may be sent: one which is being appended to can grow between the listing and the transfer, but a daemon which sends more than twice the size and a megabyte besides is not describing the same file, and a caller who reads until the end of the file (fs.ReadFile does) would otherwise have no limit on what it takes.  It is not a field of [Client], unlike [Client.MaxListMemory]: upstream has no such limit, since its sender sends the size it found when it opened the file, which only differs from the listing if the file grew in the round trip between the two, so no daemon which is not lying comes near it; and a caller who wants less has [io.LimitReader].
func maxGrowth(size int64) int64 { return size + 1<<20 }

var (
	_ fs.File        = (*file)(nil)
	_ fs.File        = (*specialFile)(nil)
	_ fs.ReadDirFile = (*dirFile)(nil)
)

// errChecksum reports data which did not survive the journey, or a file which changed while it was being sent.
var errChecksum = errors.New("checksum mismatch: the data read so far is not to be trusted")

// errExcessData reports a file which the daemon sends far more of than it listed.
var errExcessData = errors.New("daemon sent far more data than the file has")

// newFile requests the data of the one file listed on s, which it takes over.
func newFile(s *session, info *fileInfo, path string) (*file, error) {
	sum, err := protocol.NewFileHash(s.checksum, s.version, s.seed)
	if err != nil {
		return nil, err
	}
	if err := s.request(); err != nil {
		return nil, err
	}
	return &file{info: info, path: path, session: s, delta: protocol.NewDeltaReader(s.in), sum: sum}, nil
}

func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }

// Read returns the file's data as it arrives.  The protocol's checksum covers the whole file, so it can only be checked at the end: a mismatch is returned in place of [io.EOF], and data already read must then be discarded.
func (f *file) Read(p []byte) (int, error) {
	for len(f.pending) == 0 {
		if f.err != nil {
			return 0, f.err
		}
		f.receive()
	}
	n := copy(p, f.pending)
	f.pending = f.pending[n:]
	return n, nil
}

// receive takes the next piece of the delta stream, or finishes the transfer.
func (f *file) receive() {
	data, _, isEnd, err := f.delta.ReadToken()
	switch {
	case err != nil:
		if errors.Is(err, io.EOF) {
			// whatever the transport says, this is not the end of the file
			err = fmt.Errorf("%w (%v)", io.ErrUnexpectedEOF, err)
		}
		f.fail(f.session.mr.WithXferDiags(err))
	case isEnd:
		f.verify()
	case data == nil:
		f.fail(errors.New("daemon referred to a block of a basis file we do not have"))
	case f.got+int64(len(data)) > f.info.size+maxGrowth(f.info.size):
		f.fail(fmt.Errorf("%w (it was listed with %d bytes)", errExcessData, f.info.size))
	default:
		f.got += int64(len(data))
		f.sum.Write(data)
		f.pending = data // valid until the next token, which is not read before this is consumed
	}
}

// verify checks the whole-file checksum which follows the data.
func (f *file) verify() {
	want := make([]byte, f.sum.Size())
	if _, err := io.ReadFull(f.session.in, want); err != nil {
		f.fail(fmt.Errorf("read file checksum: %w", cmp.Or(noEOF(err), err)))
		return
	}
	if !bytes.Equal(f.sum.Sum(nil), want) {
		f.fail(f.session.mr.WithXferDiags(errChecksum))
		return
	}
	f.session.end()
	f.session = nil
	f.err = io.EOF
}

// noEOF turns an error which reads as end of file into a truncation, or returns nil.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// fail abandons the transfer.
func (f *file) fail(err error) {
	f.session.close()
	f.session = nil
	f.err = &fs.PathError{Op: "read", Path: f.path, Err: err}
}

// Close releases the connection, hanging up if the file has not been read to its end.
func (f *file) Close() error {
	if f.session != nil {
		f.session.close()
		f.session = nil
	}
	f.pending = nil
	f.err = &fs.PathError{Op: "read", Path: f.path, Err: fs.ErrClosed}
	return nil
}

// specialFile is an open device, pipe, or socket: it can be described but holds nothing to read.
type specialFile struct{ info *fileInfo }

func (f *specialFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *specialFile) Close() error               { return nil }

func (f *specialFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: f.info.name, Err: errors.New("not a regular file")}
}

// dirFile is an open directory, which is listed when its entries are first wanted.
type dirFile struct {
	info    *fileInfo
	load    func() ([]fs.DirEntry, error)
	loaded  bool
	entries []fs.DirEntry
	err     error // reported by ReadDir once the entries run out
}

func (d *dirFile) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *dirFile) Close() error               { return nil }

func (d *dirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: syscall.EISDIR}
}

func (d *dirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.loaded {
		d.entries, d.err = d.load()
		d.loaded = true
	}
	rest := d.entries
	if n > 0 {
		if len(rest) == 0 {
			return nil, cmp.Or(d.err, io.EOF)
		}
		rest = rest[:min(n, len(rest))]
	}
	d.entries = d.entries[len(rest):]
	if n <= 0 {
		return rest, d.err
	}
	return rest, nil
}
