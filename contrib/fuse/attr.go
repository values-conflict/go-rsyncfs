package rsyncfuse

import (
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// blockSize is the preferred I/O size reported for every file: the page size, which is what the kernel rounds to anyway.
const blockSize = 4096

// unixType is the file type bits (S_IFMT) of a Unix mode for m.
func unixType(m fs.FileMode) uint32 {
	switch {
	case m.IsDir():
		return syscall.S_IFDIR
	case m&fs.ModeSymlink != 0:
		return syscall.S_IFLNK
	case m&fs.ModeNamedPipe != 0:
		return syscall.S_IFIFO
	case m&fs.ModeSocket != 0:
		return syscall.S_IFSOCK
	case m&fs.ModeCharDevice != 0:
		return syscall.S_IFCHR
	case m&fs.ModeDevice != 0:
		return syscall.S_IFBLK
	}
	return syscall.S_IFREG
}

// unixMode is the st_mode of m: its type and permission bits, with the setuid, setgid, and sticky bits where [fs.FileMode] keeps them elsewhere.
func unixMode(m fs.FileMode) uint32 {
	u := uint32(m.Perm()) | unixType(m)
	if m&fs.ModeSetuid != 0 {
		u |= syscall.S_ISUID
	}
	if m&fs.ModeSetgid != 0 {
		u |= syscall.S_ISGID
	}
	if m&fs.ModeSticky != 0 {
		u |= syscall.S_ISVTX
	}
	return u
}

// rdev is a device number as the kernel's FUSE interface carries it, which is the 32-bit encoding of Linux's new_encode_dev (not glibc's 64-bit one).
func rdev(major, minor uint32) uint32 {
	return minor&0xff | major<<8 | (minor&^0xff)<<12
}

// fillAttr describes info to the kernel.
func (m *mount) fillAttr(a *fuse.Attr, info fs.FileInfo) {
	mode := info.Mode()
	a.Mode = unixMode(mode)
	a.Size = uint64(max(info.Size(), 0))
	a.Blocks = (a.Size + 511) / 512
	a.Blksize = blockSize

	// the kernel's times are unsigned, and the daemon says nothing of any but the modification time
	mtime := info.ModTime()
	if mtime.Unix() < 0 {
		mtime = time.Unix(0, 0)
	}
	a.SetTimes(&mtime, &mtime, &mtime)

	// only a directory's own "." entry and its parent's name are known, so this is the count of an empty one
	a.Nlink = 1
	if mode.IsDir() {
		a.Nlink = 2
	}
	// a daemon of protocol 30 or later flags every name of a file which has others, though not how many or where they are, so two is as much as is known; nothing else says it (before 30 an entry holds numbers for most files, or for all, and which it is the entry does not say)
	if e, ok := info.Sys().(*protocol.FlistEntry); ok && e.Hlinked && !mode.IsDir() {
		a.Nlink = 2
	}

	a.Uid, a.Gid = m.owner(info)
	if e, ok := info.Sys().(*protocol.FlistEntry); ok && mode&fs.ModeDevice != 0 {
		a.Rdev = rdev(e.RdevMajor, e.RdevMinor)
	}
}

// owner is who owns the file info describes: what the daemon says, unless the mount was told otherwise (and whoever mounted it, for a filesystem which says nothing).
func (m *mount) owner(info fs.FileInfo) (uid, gid uint32) {
	uid, gid = uint32(os.Getuid()), uint32(os.Getgid())
	if e, ok := info.Sys().(*protocol.FlistEntry); ok {
		uid, gid = uint32(e.UID), uint32(e.GID)
	}
	if m.uid != nil {
		uid = *m.uid
	}
	if m.gid != nil {
		gid = *m.gid
	}
	return uid, gid
}
