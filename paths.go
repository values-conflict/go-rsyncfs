package rsyncfs

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"syscall"
)

// maxLinks bounds the symbolic links followed while resolving one path (upstream MAXSYMLINKS).
const maxLinks = 40

var errOutsideModule = errors.New("symbolic link leads outside the module")

// resolve walks name within fsys, replacing every symbolic link among its directory components (and the final one, when follow is set) with the link's target, and refusing any which leads out of the filesystem.  The [Server] needs this because a client chooses its paths, which cannot be handed to an implementation like [os.DirFS] that would follow a link anywhere; the [Client] needs it to find where a link relative to a linked directory really leads.
func resolve(fsys fs.FS, name string, follow bool) (string, fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return "", nil, fs.ErrInvalid
	}
	rest := strings.Split(name, "/")
	resolved := "."
	for links := 0; ; {
		next := path.Join(resolved, rest[0])
		rest = rest[1:]
		info, err := fs.Lstat(fsys, next)
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 && (len(rest) > 0 || follow) {
			if links++; links > maxLinks {
				return "", nil, syscall.ELOOP
			}
			target, err := fs.ReadLink(fsys, next)
			if err != nil {
				return "", nil, err
			}
			joined := path.Join(resolved, target)
			if path.IsAbs(target) || !fs.ValidPath(joined) {
				return "", nil, errOutsideModule
			}
			rest = slices.Concat(strings.Split(joined, "/"), rest)
			resolved = "."
			continue
		}
		if len(rest) == 0 {
			return next, info, nil
		}
		if !info.IsDir() {
			return "", nil, syscall.ENOTDIR
		}
		resolved = next
	}
}
