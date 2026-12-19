package rsyncfuse

import (
	"bytes"
	"errors"
	"io/fs"
	"slices"
	"syscall"
	"testing"

	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/values-conflict/go-rsyncfs"
)

// everything here is a real [rsyncfs.Client] talking to a real [rsyncfs.Server], with go-fuse's bridge in between where a kernel would be
func TestLookup(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)

	tests := []struct {
		name string
		mode uint32
		size uint64
	}{
		{"hello.txt", syscall.S_IFREG | 0o644, 13},
		{"empty", syscall.S_IFREG | 0o600, 0},
		{"big.bin", syscall.S_IFREG | 0o644, bigSize},
		{"dir", syscall.S_IFDIR | 0o755, 0},
		{"link", syscall.S_IFLNK | 0o777, uint64(len("hello.txt"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := h.mustLookup(rootID, tt.name)
			if out.Mode != tt.mode {
				t.Errorf("mode = %#o, want %#o", out.Mode, tt.mode)
			}
			// the size of a directory is whatever the daemon's own filesystem says
			if out.Size != tt.size && out.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Errorf("size = %d, want %d", out.Size, tt.size)
			}
			if out.Mtime != uint64(testTime.Unix()) {
				t.Errorf("mtime = %d, want %d", out.Mtime, testTime.Unix())
			}
			if out.EntryTimeout() != DefaultTimeout || out.AttrTimeout() != DefaultTimeout {
				t.Errorf("timeouts = %v and %v, want %v", out.EntryTimeout(), out.AttrTimeout(), DefaultTimeout)
			}
		})
	}

	// go-fuse answers a name which is not there with success and no inode, which is how the kernel is told it may remember that
	t.Run("missing", func(t *testing.T) {
		out, status := h.lookup(rootID, "nonesuch")
		if status != fuse.OK || out.NodeId != 0 {
			t.Errorf("lookup of a missing name = node %d, %v, want a negative entry", out.NodeId, status)
		}
		if out.EntryTimeout() != DefaultTimeout {
			t.Errorf("a negative entry is kept for %v, want %v", out.EntryTimeout(), DefaultTimeout)
		}
	})
	t.Run("nested", func(t *testing.T) {
		dir := h.mustLookup(rootID, "dir")
		sub := h.mustLookup(dir.NodeId, "sub")
		c := h.mustLookup(sub.NodeId, "c.txt")
		if c.Size != 3 {
			t.Errorf("size = %d, want 3", c.Size)
		}
	})
}

// a name looked up again is the same inode, which is what makes st_ino mean something
func TestLookupAgainGivesTheSameInode(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)
	first := h.mustLookup(rootID, "hello.txt")
	second := h.mustLookup(rootID, "hello.txt")
	if first.NodeId != second.NodeId || first.Ino != second.Ino {
		t.Errorf("node %d (ino %d), then node %d (ino %d)", first.NodeId, first.Ino, second.NodeId, second.Ino)
	}
	if other := h.mustLookup(rootID, "empty"); other.Ino == first.Ino {
		t.Errorf("two names have the inode number %d", other.Ino)
	}
}

func TestGetattr(t *testing.T) {
	client, dials := newClient(t, testFS())
	h := newHarness(t, client, nil)
	file := h.mustLookup(rootID, "hello.txt")

	before := dials.Load()
	var out fuse.AttrOut
	if status := h.raw.GetAttr(nil, &fuse.GetAttrIn{InHeader: fuse.InHeader{NodeId: file.NodeId}}, &out); status != fuse.OK {
		t.Fatal(status)
	}
	if out.Size != 13 || out.Mode != syscall.S_IFREG|0o644 || out.Ino != file.Ino {
		t.Errorf("got %v", &out.Attr)
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("getattr made %d connections, want 1", got)
	}

	var root fuse.AttrOut
	if status := h.raw.GetAttr(nil, &fuse.GetAttrIn{InHeader: fuse.InHeader{NodeId: rootID}}, &root); status != fuse.OK {
		t.Fatal(status)
	}
	if root.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		t.Errorf("root mode = %#o, want a directory", root.Mode)
	}
}

func TestOwnership(t *testing.T) {
	client, _ := newClient(t, testFS())
	uid, gid := uint32(4242), uint32(4343)
	h := newHarness(t, client, &Options{UID: &uid, GID: &gid})
	if out := h.mustLookup(rootID, "hello.txt"); out.Uid != uid || out.Gid != gid {
		t.Errorf("owner = %d:%d, want %d:%d", out.Uid, out.Gid, uid, gid)
	}
}

func TestReadlink(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)
	link := h.mustLookup(rootID, "link")
	target, status := h.raw.Readlink(nil, &fuse.InHeader{NodeId: link.NodeId})
	if status != fuse.OK || string(target) != "hello.txt" {
		t.Errorf("readlink = %q, %v, want %q", target, status, "hello.txt")
	}
}

func TestOpenAndRead(t *testing.T) {
	client, dials := newClient(t, testFS())
	h := newHarness(t, client, nil)
	file := h.mustLookup(rootID, "hello.txt")

	before := dials.Load()
	fh, status := h.open(file.NodeId, syscall.O_RDONLY)
	if status != fuse.OK {
		t.Fatalf("open: %v", status)
	}
	got, status := h.read(file.NodeId, fh, 0, 4096)
	if status != fuse.OK || string(got) != "hello, rsync!" {
		t.Errorf("read = %q, %v", got, status)
	}
	if got, _ := h.read(file.NodeId, fh, 7, 4096); string(got) != "rsync!" {
		t.Errorf("read at 7 = %q", got)
	}
	if got, _ := h.read(file.NodeId, fh, 13, 4096); len(got) != 0 {
		t.Errorf("read at the end = %q", got)
	}
	h.release(file.NodeId, fh)
	if got := dials.Load() - before; got != 1 {
		t.Errorf("open and three reads made %d connections, want 1", got)
	}
}

func TestOpenAndReadBigFile(t *testing.T) {
	client, dials := newClient(t, testFS())
	h := newHarness(t, client, nil)
	want := testFS()["big.bin"].Data
	big := h.mustLookup(rootID, "big.bin")

	before := dials.Load()
	fh, status := h.open(big.NodeId, syscall.O_RDONLY)
	if status != fuse.OK {
		t.Fatalf("open: %v", status)
	}
	defer h.release(big.NodeId, fh)
	var got []byte
	for len(got) < bigSize {
		chunk, status := h.read(big.NodeId, fh, uint64(len(got)), 128<<10)
		if status != fuse.OK {
			t.Fatalf("read at %d: %v", len(got), status)
		}
		if len(chunk) == 0 {
			break
		}
		got = append(got, chunk...)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("read %d bytes which are not the file's %d", len(got), len(want))
	}
	if n := dials.Load() - before; n != 1 {
		t.Errorf("a whole file made %d connections, want 1", n)
	}
}

func TestOpenForWriting(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)
	file := h.mustLookup(rootID, "hello.txt")
	for _, flags := range []uint32{syscall.O_WRONLY, syscall.O_RDWR, syscall.O_RDONLY | syscall.O_TRUNC} {
		if _, status := h.open(file.NodeId, flags); status != fuse.EROFS {
			t.Errorf("open with flags %#x = %v, want EROFS", flags, status)
		}
	}
}

func TestReadDir(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)
	dir := h.mustLookup(rootID, "dir")

	got := map[string]uint32{}
	var names []string
	for _, e := range h.readDir(dir.NodeId) {
		got[e.Name] = e.Mode & syscall.S_IFMT
		names = append(names, e.Name)
	}
	want := map[string]uint32{
		".": syscall.S_IFDIR, "..": syscall.S_IFDIR,
		"a.txt": syscall.S_IFREG, "b.txt": syscall.S_IFREG, "sub": syscall.S_IFDIR,
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %d of them", names, len(want))
	}
	for name, mode := range want {
		if got[name] != mode {
			t.Errorf("%q has type %#o, want %#o", name, got[name], mode)
		}
	}
	if !slices.IsSorted(names[2:]) {
		t.Errorf("entries are not in order: %v", names)
	}
}

// the point of the directory handle: a listing is one connection, whoever asks about the names in it afterward
func TestListingCostsOneConnection(t *testing.T) {
	client, dials := newClient(t, testFS())
	h := newHarness(t, client, nil)
	dir := h.mustLookup(rootID, "many")

	before := dials.Load()
	var open fuse.OpenOut
	if status := h.raw.OpenDir(nil, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: dir.NodeId}}, &open); status != fuse.OK {
		t.Fatal(status)
	}
	defer h.raw.ReleaseDir(&fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: dir.NodeId}, Fh: open.Fh})
	if got := dials.Load() - before; got != 0 {
		t.Errorf("opendir made %d connections, want 0 (nothing is asked until an entry is)", got)
	}

	// READDIRPLUS is a readdir and a lookup of every name in it
	list := fuse.NewDirEntryList(make([]byte, 128<<10), 0)
	in := &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: dir.NodeId}, Fh: open.Fh, Size: 128 << 10}
	if status := h.raw.ReadDirPlus(nil, in, list); status != fuse.OK {
		t.Fatal(status)
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("listing 20 files with their attributes made %d connections, want 1", got)
	}

	// and the names are known to the bridge now, with their attributes from the listing
	if got := len(list.Bytes()); got == 0 {
		t.Errorf("READDIRPLUS gave nothing")
	}
}

func TestLookupCostsOneConnection(t *testing.T) {
	client, dials := newClient(t, testFS())
	h := newHarness(t, client, nil)
	before := dials.Load()
	h.mustLookup(rootID, "hello.txt")
	if got := dials.Load() - before; got != 1 {
		t.Errorf("lookup made %d connections, want 1", got)
	}
}

// the directory handle holds on to what it listed, which does not change under a reader: a restart of the listing is the same listing
func TestReadDirSeekAndRelease(t *testing.T) {
	client, dials := newClient(t, testFS())
	root, _ := newRoot(client, nil)
	d := &dirHandle{n: root}
	var names []string
	for {
		e, errno := d.Readdirent(nil)
		if errno != 0 {
			t.Fatal(errno)
		}
		if e == nil {
			break
		}
		names = append(names, e.Name)
	}
	if len(names) < 3 || names[0] != "." || names[1] != ".." {
		t.Fatalf("entries = %v", names)
	}
	before := dials.Load()
	if errno := d.Seekdir(nil, 0); errno != 0 {
		t.Fatal(errno)
	}
	if e, _ := d.Readdirent(nil); e == nil || e.Name != "." {
		t.Errorf("after a seek to 0, got %v", e)
	}
	if errno := d.Seekdir(nil, uint64(len(names))+1); errno != syscall.EINVAL {
		t.Errorf("seek past the end = %v, want EINVAL", errno)
	}
	if got := dials.Load() - before; got != 0 {
		t.Errorf("seeking asked the daemon %d times, want 0", got)
	}
	d.Releasedir(nil, 0)
	if e, errno := d.Readdirent(nil); e != nil || errno != 0 {
		t.Errorf("after release: %v, %v", e, errno)
	}
}

// a listing which comes up short is delivered as far as it goes, and then it is an error
func TestIncompleteListing(t *testing.T) {
	partial := listingFS{
		entries: []fs.DirEntry{fs.FileInfoToDirEntry(info{name: "x", mode: 0o644})},
		err:     syscall.EIO,
	}
	root, _ := newRoot(partial, nil)
	d := &dirHandle{n: root}

	var names []string
	var final syscall.Errno
	for range 10 {
		e, errno := d.Readdirent(nil)
		if errno != 0 {
			final = errno
			break
		}
		if e == nil {
			break
		}
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{".", "..", "x"}) || final != syscall.EIO {
		t.Errorf("got %v then %v, want the entries and then EIO", names, final)
	}
	if e, errno := d.Readdirent(nil); e != nil || errno != 0 {
		t.Errorf("the error was reported again: %v, %v", e, errno)
	}
}

func TestFailedListing(t *testing.T) {
	root, _ := newRoot(listingFS{err: &fs.PathError{Op: "readdir", Path: ".", Err: fs.ErrPermission}}, nil)
	d := &dirHandle{n: root}
	if e, errno := d.Readdirent(nil); e != nil || errno != syscall.EACCES {
		t.Errorf("a listing which failed altogether gave %v, %v, want EACCES at once", e, errno)
	}
}

// listingFS is a filesystem whose root lists as it is told to.
type listingFS struct {
	entries []fs.DirEntry
	err     error
}

func (l listingFS) Open(name string) (fs.File, error) { return nil, fs.ErrNotExist }

func (l listingFS) ReadDir(name string) ([]fs.DirEntry, error) { return l.entries, l.err }

// a name which is not in the snapshot is asked of the daemon, as it would be without a handle
func TestDirHandleLookupFallsBack(t *testing.T) {
	client, dials := newClient(t, testFS())
	root, _ := newRoot(client, nil)
	d := &dirHandle{n: root, loaded: true} // loaded, and empty
	before := dials.Load()
	var out fuse.EntryOut
	if _, errno := d.Lookup(nil, "nonesuch", &out); errno != syscall.ENOENT {
		t.Errorf("lookup of a name not in the snapshot = %v, want ENOENT", errno)
	}
	if got := dials.Load() - before; got != 1 {
		t.Errorf("made %d connections, want 1", got)
	}
}

// missFS is a filesystem which has nothing, and says so the way a daemon of protocol 30 or older does: with an I/O error as well, which it reports of every name which is not there.
type missFS struct{}

func (missFS) Open(name string) (fs.File, error) {
	if name == "." {
		return nil, fs.ErrNotExist
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: errors.Join(fs.ErrNotExist, rsyncfs.ErrIncompleteList)}
}

// the kernel asks about names which are not there all day, so a daemon which calls every one of them incomplete must still be answered with "no such file"
func TestLookupOfAMissingNameWhichTheDaemonCallsIncomplete(t *testing.T) {
	h := newHarness(t, missFS{}, nil)
	// "no such file" is told to go-fuse as ENOENT, and it passes that on as a negative entry, which is what the kernel may remember; an I/O error would be neither
	if out, status := h.lookup(rootID, "nonesuch"); status != fuse.OK || out.NodeId != 0 {
		t.Errorf("lookup = node %d, %v, want a negative entry", out.NodeId, status)
	}
}

// and what is listed of a directory which came up short is still an I/O error, whatever else the daemon said of it
func TestListingWhichTheDaemonCallsIncompleteAndMissing(t *testing.T) {
	root, _ := newRoot(listingFS{err: errors.Join(fs.ErrNotExist, rsyncfs.ErrIncompleteList)}, nil)
	d := &dirHandle{n: root}
	if e, errno := d.Readdirent(nil); e != nil || errno != syscall.EIO {
		t.Errorf("got %v, %v, want EIO at once", e, errno)
	}
}

// a program divides by the block size and sizes a buffer by the length of a name, which go-fuse's zeros would not do
func TestStatfs(t *testing.T) {
	client, _ := newClient(t, testFS())
	h := newHarness(t, client, nil)
	var out fuse.StatfsOut
	if status := h.raw.StatFs(nil, &fuse.InHeader{NodeId: rootID}, &out); status != fuse.OK {
		t.Fatal(status)
	}
	if out.Bsize != 4096 || out.Frsize != 4096 || out.NameLen != 255 {
		t.Errorf("bsize %d, frsize %d, namelen %d, want 4096, 4096, 255", out.Bsize, out.Frsize, out.NameLen)
	}
	if out.Blocks != 0 || out.Bfree != 0 || out.Bavail != 0 || out.Files != 0 {
		t.Errorf("counts are %+v, want none: the protocol does not say", out)
	}
}
