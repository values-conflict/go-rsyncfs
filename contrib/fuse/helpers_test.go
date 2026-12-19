package rsyncfuse

import (
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/values-conflict/go-rsyncfs"
)

// testTime is the modification time of everything in [testFS], in whole seconds because that is all every protocol version carries.
var testTime = time.Unix(1700000000, 0)

// bigSize is the length of big.bin: a few megabytes, and not a multiple of anything.
const bigSize = 3<<20 + 123

// bigData is n bytes which differ from one place to the next, so that a read of the wrong offset cannot pass.
func bigData(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2))
	b := make([]byte, n+8)
	for i := 0; i < n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], r.Uint64())
	}
	return b[:n]
}

// testFS is a module with a little of everything.
func testFS() fstest.MapFS {
	dir := &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: testTime}
	fsys := fstest.MapFS{
		".":             dir,
		"dir":           dir,
		"dir/sub":       dir,
		"many":          dir,
		"hello.txt":     {Data: []byte("hello, rsync!"), Mode: 0o644, ModTime: testTime},
		"empty":         {Mode: 0o600, ModTime: testTime},
		"big.bin":       {Data: bigData(bigSize), Mode: 0o644, ModTime: testTime},
		"dir/a.txt":     {Data: []byte("a"), Mode: 0o644, ModTime: testTime},
		"dir/b.txt":     {Data: []byte("bb"), Mode: 0o755, ModTime: testTime},
		"dir/sub/c.txt": {Data: []byte("ccc"), Mode: 0o644, ModTime: testTime},
		"link":          {Data: []byte("hello.txt"), Mode: fs.ModeSymlink | 0o777, ModTime: testTime},
	}
	for i := range 20 {
		fsys[fmt.Sprintf("many/f%02d.txt", i)] = &fstest.MapFile{Data: []byte{byte(i)}, Mode: 0o644, ModTime: testTime}
	}
	return fsys
}

// newClient serves fsys as the module "data" in this process, and returns a [rsyncfs.Client] for it along with a count of the connections it has made.
func newClient(t *testing.T, fsys fs.FS) (*rsyncfs.Client, *atomic.Int32) {
	t.Helper()
	server, err := rsyncfs.NewServer(&rsyncfs.ServerModule{Name: "data", FS: fsys})
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	return &rsyncfs.Client{
		Module: "data",
		Dial: func(string) (io.ReadWriteCloser, error) {
			dials.Add(1)
			a, b := rsyncfs.BufPipe()
			go func() {
				defer b.Close()
				_ = server.HandleConnection(b) // a client which hangs up early is how a read ends before the file does
			}()
			return a, nil
		},
	}, &dials
}

// harness drives a mounted filesystem the way the kernel does, without a kernel: the requests go straight to go-fuse's bridge.
type harness struct {
	t   *testing.T
	raw fuse.RawFileSystem
}

func newHarness(t *testing.T, fsys fs.FS, opts *Options) *harness {
	t.Helper()
	root, fsOpts := newRoot(fsys, opts)
	return &harness{t: t, raw: fusefs.NewNodeFS(root, fsOpts)}
}

const rootID = fuse.FUSE_ROOT_ID

func (h *harness) lookup(parent uint64, name string) (fuse.EntryOut, fuse.Status) {
	var out fuse.EntryOut
	status := h.raw.Lookup(nil, &fuse.InHeader{NodeId: parent}, name, &out)
	return out, status
}

func (h *harness) mustLookup(parent uint64, name string) fuse.EntryOut {
	h.t.Helper()
	out, status := h.lookup(parent, name)
	if status != fuse.OK {
		h.t.Fatalf("lookup %q: %v", name, status)
	}
	return out
}

func (h *harness) open(id uint64, flags uint32) (uint64, fuse.Status) {
	var out fuse.OpenOut
	status := h.raw.Open(nil, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: id}, Flags: flags}, &out)
	return out.Fh, status
}

func (h *harness) read(id, fh, off uint64, size uint32) ([]byte, fuse.Status) {
	in := &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: id}, Fh: fh, Offset: off, Size: size}
	res, status := h.raw.Read(nil, in, make([]byte, size))
	if status != fuse.OK {
		return nil, status
	}
	data, status := res.Bytes(make([]byte, size))
	return append([]byte(nil), data...), status
}

func (h *harness) release(id, fh uint64) {
	h.raw.Release(nil, &fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: id}, Fh: fh})
}

// readDir lists the directory the way a plain readdir does.
func (h *harness) readDir(id uint64) []fuse.DirEntry {
	h.t.Helper()
	var open fuse.OpenOut
	if status := h.raw.OpenDir(nil, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: id}}, &open); status != fuse.OK {
		h.t.Fatalf("opendir: %v", status)
	}
	defer h.raw.ReleaseDir(&fuse.ReleaseIn{InHeader: fuse.InHeader{NodeId: id}, Fh: open.Fh})
	list := fuse.NewDirEntryList(make([]byte, 64<<10), 0)
	in := &fuse.ReadIn{InHeader: fuse.InHeader{NodeId: id}, Fh: open.Fh, Size: 64 << 10}
	if status := h.raw.ReadDir(nil, in, list); status != fuse.OK {
		h.t.Fatalf("readdir: %v", status)
	}
	entries, err := fuse.ParseDirEntries(list.Bytes())
	if err != nil {
		h.t.Fatal(err)
	}
	return entries
}
