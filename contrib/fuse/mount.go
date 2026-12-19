// Package rsyncfuse mounts an [io/fs.FS] as a read-only FUSE filesystem, which is how a [rsyncfs.Client] (an rsync daemon seen as a filesystem) becomes a directory that any program can read.
//
// The Client is the one this is built for, and it works because of what [rsyncfs] promises of it: every operation stands alone and costs a connection of its own, so the kernel can ask in any order and as often as it likes.  What follows from that is the whole design:
//
//   - the kernel is told to remember names and attributes ([Options.EntryTimeout], [Options.AttrTimeout]), since each question it has to ask again is a trip to the daemon
//   - a directory is listed once per open (not once per entry), and the listing answers the lookups of the same readdir, which is the difference between one connection and one for every file when something runs `ls -l`
//   - a file is one stream, so reads which arrive in order cost nothing extra, those which arrive out of order (the kernel reads ahead in parallel) are served from a window of what was just read, and only a read which really goes back starts the file over
//
// Any other [io/fs.FS] works the same way, with the same costs measured in whatever it charges for an operation.  The package spawns no goroutines of its own (go-fuse serves each request in one, as it does for every filesystem).
package rsyncfuse

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"syscall"
	"time"

	fusefs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// DefaultTimeout is how long the kernel trusts what it has been told of a name or its attributes, unless [Options] says otherwise.  Every question it has to ask again costs a connection to the daemon, so this is the dial between fresh and chatty (NFS has the same one, and picks between 3 and 60 seconds).
const DefaultTimeout = 10 * time.Second

// Options configures a mount.  The zero value is usable, and a nil *Options is the zero value.
type Options struct {
	// Name is the name of the filesystem in the mount table, as mount(8)
	// and df(1) show it.  Empty means "rsyncfs".
	Name string

	// EntryTimeout is how long the kernel may remember that a name
	// exists (or that it does not), and AttrTimeout how long it may
	// remember a file's attributes.  The size and modification time are
	// among them, and are also how the kernel decides that file data it
	// has kept is out of date.  Zero means DefaultTimeout.
	EntryTimeout time.Duration
	AttrTimeout  time.Duration

	// UID and GID, if set, own every file, in place of the ids which the
	// daemon reports (which mean something on its host, and rarely here).
	UID *uint32
	GID *uint32

	// AllowOther lets users other than the one who mounted see the
	// filesystem.  fusermount refuses it unless user_allow_other is set
	// in /etc/fuse.conf.
	AllowOther bool

	// DirectMount mounts with mount(2) itself, which needs
	// CAP_SYS_ADMIN, and tries fusermount only if that fails.  It is for
	// places which have no fusermount.
	DirectMount bool

	// Debug logs every request to the kernel (on Logger, or the standard
	// logger when that is nil).
	Debug bool

	// Logger, if set, receives the cause of each error which can only be
	// told to the application as "input/output error", and go-fuse's own
	// diagnostics.  Nil means they are not logged.
	Logger *log.Logger
}

// mount is what every node of one mounted filesystem shares.
type mount struct {
	fsys     fs.FS
	uid, gid *uint32
	logger   *log.Logger
}

// Mount mounts fsys, read-only, on the directory mountpoint and starts serving it.  The caller waits for it with [fuse.Server.Wait] and ends it with [fuse.Server.Unmount].
//
// The root is looked at first, so that a daemon which cannot be reached or refuses is an error here and not a mount which fails inside mount(2).
//
// With [Options.DirectMount] set, mount(2) is tried first, then fusermount, and a failure of both is both errors (go-fuse alone would say only the second).
func Mount(mountpoint string, fsys fs.FS, opts *Options) (*fuse.Server, error) {
	// a root which cannot be had is told here, as it is: found out inside mount(2) it is only "input/output error", and a mount may be left half made
	if _, err := fs.Stat(fsys, "."); err != nil {
		return nil, fmt.Errorf("root: %w", err)
	}
	if opts != nil && opts.DirectMount {
		root, fsOpts := newRoot(fsys, opts)
		fsOpts.DirectMountStrict = true
		// read-only is a flag to mount(2), which is how every kernel takes it, and not all of them take it as an option in the data too
		fsOpts.Options = nil
		server, directErr := fusefs.Mount(mountpoint, root, fsOpts)
		if directErr == nil {
			return server, nil
		}
		// the first attempt used up its root, so this one gets its own
		root, fsOpts = newRoot(fsys, opts)
		server, err := fusefs.Mount(mountpoint, root, fsOpts)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("mount(2): %w", directErr), fmt.Errorf("fusermount: %w", err))
		}
		return server, nil
	}
	root, fsOpts := newRoot(fsys, opts)
	return fusefs.Mount(mountpoint, root, fsOpts)
}

// newRoot is the root of the filesystem and the options to serve it with, which is as far as Mount goes without a kernel.
func newRoot(fsys fs.FS, opts *Options) (*node, *fusefs.Options) {
	if opts == nil {
		opts = &Options{}
	}
	entry := cmp.Or(opts.EntryTimeout, DefaultTimeout)
	attr := cmp.Or(opts.AttrTimeout, DefaultTimeout)
	name := cmp.Or(opts.Name, "rsyncfs")

	root := &node{m: &mount{fsys: fsys, uid: opts.UID, gid: opts.GID, logger: opts.Logger}, path: "."}
	return root, &fusefs.Options{
		EntryTimeout:    &entry,
		AttrTimeout:     &attr,
		NegativeTimeout: &entry,
		// a file which the daemon says has no permissions has none
		NullPermissions: true,
		MountOptions: fuse.MountOptions{
			FsName:     name,
			Name:       name,
			AllowOther: opts.AllowOther,
			Debug:      opts.Debug,
			Logger:     opts.Logger,
			// fusermount takes "ro" as an option, and mount(2) as a flag (see Mount)
			DirectMountFlags: directMountFlags,
			Options:          []string{"ro"},
			// the daemon has none to offer, and a kernel which is told so asks no more
			DisableXAttrs: true,
		},
		Logger: opts.Logger,
	}
}

// directMountFlags is what mount(2) is given when [Options.DirectMount] is set: the flags fusermount always uses, and read-only.
const directMountFlags = syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_RDONLY
