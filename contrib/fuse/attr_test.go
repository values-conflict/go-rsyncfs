package rsyncfuse

import (
	"io/fs"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestUnixMode(t *testing.T) {
	tests := []struct {
		name string
		in   fs.FileMode
		want uint32
	}{
		{"regular", 0o644, syscall.S_IFREG | 0o644},
		{"directory", fs.ModeDir | 0o755, syscall.S_IFDIR | 0o755},
		{"symlink", fs.ModeSymlink | 0o777, syscall.S_IFLNK | 0o777},
		{"fifo", fs.ModeNamedPipe | 0o600, syscall.S_IFIFO | 0o600},
		{"socket", fs.ModeSocket | 0o600, syscall.S_IFSOCK | 0o600},
		{"char device", fs.ModeDevice | fs.ModeCharDevice | 0o660, syscall.S_IFCHR | 0o660},
		{"block device", fs.ModeDevice | 0o660, syscall.S_IFBLK | 0o660},
		{"setuid", fs.ModeSetuid | 0o755, syscall.S_IFREG | syscall.S_ISUID | 0o755},
		{"setgid directory", fs.ModeDir | fs.ModeSetgid | 0o775, syscall.S_IFDIR | syscall.S_ISGID | 0o775},
		{"sticky directory", fs.ModeDir | fs.ModeSticky | 0o777, syscall.S_IFDIR | syscall.S_ISVTX | 0o777},
		{"no permissions", 0, syscall.S_IFREG},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unixMode(tt.in); got != tt.want {
				t.Errorf("unixMode(%v) = %#o, want %#o", tt.in, got, tt.want)
			}
		})
	}
}

// the encoding is Linux's new_encode_dev, which for small numbers is the familiar major<<8 | minor (/dev/null, 1:3, is 0x103)
func TestRdev(t *testing.T) {
	tests := []struct {
		name         string
		major, minor uint32
		want         uint32
	}{
		{"null", 1, 3, 0x103},
		{"sda1", 8, 1, 0x801},
		{"nvme0n1p1", 259, 1, 0x10301},
		{"minor past eight bits", 8, 300, 0x10082c},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rdev(tt.major, tt.minor); got != tt.want {
				t.Errorf("rdev(%d, %d) = %#x, want %#x", tt.major, tt.minor, got, tt.want)
			}
		})
	}
}

// info is a [fs.FileInfo] with whatever a test needs it to say.
type info struct {
	name string
	mode fs.FileMode
	size int64
	time time.Time
	sys  any
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return i.size }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return i.time }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return i.sys }

func TestFillAttr(t *testing.T) {
	mtime := time.Unix(1700000000, 123)
	t.Run("regular file", func(t *testing.T) {
		var a fuse.Attr
		(&mount{}).fillAttr(&a, info{mode: 0o640, size: 1000, time: mtime})
		if a.Mode != syscall.S_IFREG|0o640 || a.Size != 1000 || a.Blocks != 2 || a.Blksize != blockSize || a.Nlink != 1 {
			t.Errorf("got %v", &a)
		}
		if a.Mtime != 1700000000 || a.Mtimensec != 123 || a.Atime != a.Mtime || a.Ctime != a.Mtime {
			t.Errorf("times: %v", &a)
		}
	})
	// the daemon flags the names of a file which has others, and that is all it says of them
	t.Run("hard link", func(t *testing.T) {
		var a fuse.Attr
		(&mount{}).fillAttr(&a, info{mode: 0o644, sys: &protocol.FlistEntry{Hlinked: true}})
		if a.Nlink != 2 {
			t.Errorf("nlink = %d, want 2 (it has at least one other name)", a.Nlink)
		}
		(&mount{}).fillAttr(&a, info{mode: 0o644, sys: &protocol.FlistEntry{}})
		if a.Nlink != 1 {
			t.Errorf("nlink = %d, want 1 for a file with one name", a.Nlink)
		}
		// the numbers of an older protocol are not a claim of links: every regular file may have them
		(&mount{}).fillAttr(&a, info{mode: 0o644, sys: &protocol.FlistEntry{Dev: 1, Ino: 2}})
		if a.Nlink != 1 {
			t.Errorf("nlink = %d, want 1 from a device and inode alone", a.Nlink)
		}
	})
	t.Run("directory", func(t *testing.T) {
		var a fuse.Attr
		(&mount{}).fillAttr(&a, info{mode: fs.ModeDir | 0o755, size: 4096})
		if !a.IsDir() || a.Nlink != 2 {
			t.Errorf("got %v", &a)
		}
	})
	t.Run("before 1970", func(t *testing.T) {
		var a fuse.Attr
		(&mount{}).fillAttr(&a, info{time: time.Unix(-5, 0)})
		if a.Mtime != 0 {
			t.Errorf("mtime = %d, want 0 (the kernel's times do not go negative)", a.Mtime)
		}
	})
	t.Run("negative size", func(t *testing.T) {
		var a fuse.Attr
		(&mount{}).fillAttr(&a, info{size: -1})
		if a.Size != 0 {
			t.Errorf("size = %d, want 0", a.Size)
		}
	})
	t.Run("device", func(t *testing.T) {
		var a fuse.Attr
		e := &protocol.FlistEntry{RdevMajor: 8, RdevMinor: 1}
		(&mount{}).fillAttr(&a, info{mode: fs.ModeDevice, sys: e})
		if !a.IsBlock() || a.Rdev != 0x801 {
			t.Errorf("got %v", &a)
		}
	})
}

func TestOwner(t *testing.T) {
	uid, gid := uint32(1234), uint32(5678)
	daemon := info{sys: &protocol.FlistEntry{UID: 1001, GID: 1002}}
	tests := []struct {
		name         string
		m            mount
		info         fs.FileInfo
		wantU, wantG uint32
	}{
		{"the daemon's ids", mount{}, daemon, 1001, 1002},
		{"overridden", mount{uid: &uid, gid: &gid}, daemon, 1234, 5678},
		{"only the user overridden", mount{uid: &uid}, daemon, 1234, 1002},
		{"a filesystem which says nothing", mount{}, info{}, uint32(os.Getuid()), uint32(os.Getgid())},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, g := tt.m.owner(tt.info)
			if u != tt.wantU || g != tt.wantG {
				t.Errorf("owner = %d:%d, want %d:%d", u, g, tt.wantU, tt.wantG)
			}
		})
	}
}
