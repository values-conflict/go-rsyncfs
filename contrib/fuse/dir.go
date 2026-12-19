package rsyncfuse

import (
	"context"
	"io/fs"
	"syscall"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// dirHandle is an open directory: a snapshot of its listing, taken once, which answers the readdir and every lookup the kernel makes of the names in it (READDIRPLUS asks for both at once, and ls -l is mostly that).  Without it each of those lookups would be a connection to the daemon.
type dirHandle struct {
	n *node

	// the bridge calls these one at a time for a handle, so none of this needs a lock
	loaded   bool
	list     []fuse.DirEntry        // "." and "..", then the entries
	byName   map[string]fs.DirEntry // the entries, for the lookups
	failure  syscall.Errno          // why the listing is empty, or ends where it does
	reported bool                   // failure has been returned
	next     int                    // the index in list of the next entry to give
}

var (
	_ fusefs.FileReaddirenter = (*dirHandle)(nil)
	_ fusefs.FileLookuper     = (*dirHandle)(nil)
	_ fusefs.FileSeekdirer    = (*dirHandle)(nil)
	_ fusefs.FileReleasedirer = (*dirHandle)(nil)
)

// load takes the snapshot.  A listing which fails altogether is an error from the first entry on, but one which only came up short (the daemon hit I/O errors while it built the list) gives what there is, and then the error: a reader gets every name it can, and still learns that the list is not to be trusted.
func (d *dirHandle) load() {
	if d.loaded {
		return
	}
	d.loaded = true
	entries, err := fs.ReadDir(d.n.m.fsys, d.n.path)
	if err != nil {
		d.failure = d.n.m.failList("readdir", d.n.path, err)
		if len(entries) == 0 {
			return
		}
	}
	d.list = make([]fuse.DirEntry, 0, len(entries)+2)
	d.list = append(d.list,
		fuse.DirEntry{Name: ".", Mode: syscall.S_IFDIR},
		fuse.DirEntry{Name: "..", Mode: syscall.S_IFDIR},
	)
	d.byName = make(map[string]fs.DirEntry, len(entries))
	for _, e := range entries {
		d.list = append(d.list, fuse.DirEntry{Name: e.Name(), Mode: unixType(e.Type())})
		d.byName[e.Name()] = e
	}
}

// Readdirent gives the next entry, or nil at the end.
func (d *dirHandle) Readdirent(ctx context.Context) (*fuse.DirEntry, syscall.Errno) {
	d.load()
	if d.next < len(d.list) {
		e := d.list[d.next]
		d.next++
		e.Off = uint64(d.next)
		return &e, 0
	}
	if d.failure != 0 && !d.reported {
		d.reported = true
		return nil, d.failure
	}
	return nil, 0
}

// Seekdir moves to an offset which Readdirent gave (or to 0, the start).
func (d *dirHandle) Seekdir(ctx context.Context, off uint64) syscall.Errno {
	d.load()
	if off > uint64(len(d.list)) {
		return syscall.EINVAL
	}
	d.next = int(off)
	return 0
}

// Lookup answers for a name which Readdirent has just given, from the snapshot.  Any other name is asked of the daemon, as it would be without a handle.
func (d *dirHandle) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fusefs.Inode, syscall.Errno) {
	e, ok := d.byName[name]
	if !ok {
		return d.n.Lookup(ctx, name, out)
	}
	info, err := e.Info()
	if err != nil {
		return nil, d.n.m.fail("lookup", name, err)
	}
	return d.n.child(ctx, name, info, out), 0
}

// Releasedir lets the snapshot go.
func (d *dirHandle) Releasedir(ctx context.Context, releaseFlags uint32) {
	d.list, d.byName = nil, nil
	d.loaded, d.next = true, 0
}
