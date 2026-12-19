package rsyncfuse

import (
	"context"
	"io/fs"
	"path"
	"syscall"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// node is one file, directory, or symbolic link of the mounted filesystem, known by its path in it.
type node struct {
	fusefs.Inode
	m    *mount
	path string // a valid [fs.ValidPath] name, "." for the root
}

var (
	_ fusefs.InodeEmbedder      = (*node)(nil)
	_ fusefs.NodeGetattrer      = (*node)(nil)
	_ fusefs.NodeLookuper       = (*node)(nil)
	_ fusefs.NodeReadlinker     = (*node)(nil)
	_ fusefs.NodeOpener         = (*node)(nil)
	_ fusefs.NodeOpendirHandler = (*node)(nil)
	_ fusefs.NodeStatfser       = (*node)(nil)
)

// Getattr describes the node, which costs a question to the daemon unless the kernel still trusts the last answer.
func (n *node) Getattr(ctx context.Context, _ fusefs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, err := fs.Lstat(n.m.fsys, n.path)
	if err != nil {
		return n.m.fail("getattr", n.path, err)
	}
	n.m.fillAttr(&out.Attr, info)
	return 0
}

// Lookup finds the child called name.
func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fusefs.Inode, syscall.Errno) {
	child := path.Join(n.path, name)
	info, err := fs.Lstat(n.m.fsys, child)
	if err != nil {
		return nil, n.m.fail("lookup", child, err)
	}
	return n.child(ctx, name, info, out), 0
}

// child is the inode of the child called name, which info describes, and the answer to the kernel's question about it.  An inode which the kernel already knows by that name (and of the same type) is the one to give again, so that a file keeps its number for as long as it is remembered, however often it is looked up.
func (n *node) child(ctx context.Context, name string, info fs.FileInfo, out *fuse.EntryOut) *fusefs.Inode {
	n.m.fillAttr(&out.Attr, info)
	mode := unixType(info.Mode())
	if existing := n.GetChild(name); existing != nil && existing.Mode() == mode {
		return existing
	}
	return n.NewInode(ctx, &node{m: n.m, path: path.Join(n.path, name)}, fusefs.StableAttr{Mode: mode})
}

// Readlink is the target of a symbolic link.
func (n *node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	target, err := fs.ReadLink(n.m.fsys, n.path)
	if err != nil {
		return nil, n.m.fail("readlink", n.path, err)
	}
	return []byte(target), 0
}

// Open opens a regular file for reading, and starts its transfer: of the operations which cost a connection, this is the one which makes the next reads free.
func (n *node) Open(ctx context.Context, flags uint32) (fusefs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY || flags&syscall.O_TRUNC != 0 {
		return nil, 0, syscall.EROFS
	}
	h, errno := newFileHandle(n.m, n.path)
	if errno != 0 {
		return nil, 0, errno
	}
	// what the kernel has kept of the file is good for as long as its size and modification time say so, which is the same bet rsync's own quick check makes
	return h, fuse.FOPEN_KEEP_CACHE, 0
}

// OpendirHandle opens a directory.  Nothing is asked of the daemon yet: the listing is taken when the first entry is wanted, and kept until the handle is released.
func (n *node) OpendirHandle(ctx context.Context, flags uint32) (fusefs.FileHandle, uint32, syscall.Errno) {
	return &dirHandle{n: n}, 0, 0
}

// Statfs says what nobody has told the adapter: the protocol knows nothing of how big a module is or of what space is free on its host, so the counts stay zero, but the sizes which a program divides or allocates by are not left at go-fuse's zeros.  The names are as long as a Linux name may be.
func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	out.Bsize, out.Frsize, out.NameLen = blockSize, blockSize, 255
	return 0
}
