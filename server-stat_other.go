//go:build !unix

package rsyncfs

import "io/fs"

// statOf extracts what the operating system knows about a file: nothing, on this platform.
func statOf(fs.FileInfo) systemStat { return systemStat{} }
