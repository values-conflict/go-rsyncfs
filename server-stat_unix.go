//go:build unix

package rsyncfs

import (
	"io/fs"
	"syscall"
)

// statOf extracts what the operating system knows about a file, for filesystems which carry it.
func statOf(info fs.FileInfo) systemStat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return systemStat{}
	}
	return systemStat{
		uid:   st.Uid,
		gid:   st.Gid,
		dev:   int64(st.Dev),
		ino:   int64(st.Ino),
		nlink: int64(st.Nlink),
	}
}
