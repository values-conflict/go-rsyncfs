package rsyncfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// fileEntry is one file list entry and where it lives in the module.
type fileEntry struct {
	name       string // as listed to the client, relative to the argument which brought it in
	source     string // path within the module filesystem
	mode       fs.FileMode
	size       int64
	modTime    time.Time
	linkTarget string
	stat       systemStat
	topDir     bool // a directory the client named (upstream FLAG_TOP_DIR)
	noContent  bool // a directory whose contents are not in this list
}

// systemStat is what a filesystem knows about a file beyond [fs.FileInfo]; zero where it knows nothing.
type systemStat struct {
	uid, gid        uint32
	dev, ino, nlink int64
}

// complain sends the client a transfer error, which also makes it exit unsuccessfully.
func (st *transferState) complain(format string, args ...any) error {
	return st.mw.SendMsg(mux.MsgErrorXfer, []byte("rsync: [sender] "+fmt.Sprintf(format, args...)+"\n"))
}

// inform sends the client an informational message.
func (st *transferState) inform(format string, args ...any) error {
	return st.mw.SendMsg(mux.MsgInfo, []byte(fmt.Sprintf(format, args...)+"\n"))
}

// fail reports that op on the named file failed, remembering the I/O error for the client unless the file merely does not exist.
func (st *transferState) fail(op, name string, err error) error {
	if !errors.Is(err, fs.ErrNotExist) {
		st.ioError |= protocol.IOERRGeneral
	}
	// the module filesystem's own path is no business of the client's
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return st.complain("%s %q (in %s) failed: %v", op, name, st.mod.Name, err)
}

// buildFileList assembles the file list the client asked for, in upstream flist sort order (flist_sort_and_clean / f_name_cmp), so that index i is the NDX of entries[i] on the wire.  Duplicates are kept: both ends discard them without renumbering.
func (st *transferState) buildFileList() error {
	for _, source := range sourceArgs(st.req.paths, st.mod.Name, st.req.protectArgs) {
		for _, name := range expandWildcards(st.mod.FS, source.pattern) {
			if err := st.addSource(name, source.contents); err != nil {
				return err
			}
		}
	}
	slices.SortStableFunc(st.entries, func(a, b fileEntry) int {
		return flistNameCmp(a.name, a.mode.IsDir(), b.name, b.mode.IsDir(), st.ver)
	})
	return nil
}

// addSource lists what one path argument names (upstream send_file_list).  The returned error is a failure to talk to the client; trouble with the files is reported to the client instead.
func (st *transferState) addSource(name string, contents bool) error {
	source, info, err := resolve(st.mod.FS, name, contents)
	if err == nil && contents && !info.IsDir() {
		err = errors.New("not a directory")
	}
	if err != nil {
		if st.req.ignoreMissing && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return st.fail("link_stat", name, err)
	}

	listed := path.Base(name)
	if contents {
		listed = "."
	}
	if info.IsDir() && !st.req.recurse && !st.req.dirs {
		return st.inform("skipping directory %s", listed)
	}
	if !st.req.recurse && !(st.req.dirs && contents) {
		return st.add(listed, source, info, false, true)
	}
	if err := st.add(listed, source, info, true, false); err != nil || !info.IsDir() {
		return err
	}
	prefix := ""
	if !contents {
		prefix = listed + "/"
	}
	return st.addContents(source, prefix)
}

// addContents lists the contents of the directory at dir, and below it when recursing.
func (st *transferState) addContents(dir, prefix string) error {
	if st.shallow && prefix != "" {
		return nil // every name in here would be below the first level
	}
	children, err := fs.ReadDir(st.mod.FS, dir)
	if err != nil {
		if err := st.fail("opendir", dir, err); err != nil {
			return err
		}
	}
	var subdirs []string
	for _, child := range children {
		source := path.Join(dir, child.Name())
		info, err := child.Info()
		if err != nil {
			if err := st.fail("stat", source, err); err != nil {
				return err
			}
			continue
		}
		if err := st.add(prefix+child.Name(), source, info, false, !st.req.recurse); err != nil {
			return err
		}
		if info.IsDir() {
			subdirs = append(subdirs, child.Name())
		}
	}
	if !st.req.recurse {
		return nil
	}
	for _, sub := range subdirs {
		if err := st.addContents(path.Join(dir, sub), prefix+sub+"/"); err != nil {
			return err
		}
	}
	return nil
}

// add appends one file to the list.  Only regular files, directories, and symbolic links are served.
func (st *transferState) add(listed, source string, info fs.FileInfo, topDir, noContent bool) error {
	if len(listed) >= protocol.MaxPathLen {
		return st.fail("send", source, errors.New("file name too long"))
	}
	e := fileEntry{
		name:    listed,
		source:  source,
		mode:    info.Mode(),
		size:    info.Size(),
		modTime: info.ModTime(),
		stat:    statOf(info),
	}
	if e.modTime.IsZero() {
		// synthetic filesystems may keep no times at all; a fixed time keeps the client from seeing a change on every visit
		e.modTime = time.Unix(0, 0)
	}
	switch e.mode.Type() {
	case 0:
	case fs.ModeDir:
		e.topDir = topDir
		e.noContent = noContent
	case fs.ModeSymlink:
		target, err := fs.ReadLink(st.mod.FS, source)
		if err != nil {
			return st.fail("readlink", source, err)
		}
		e.linkTarget = target
		e.size = int64(len(target))
	default:
		return st.inform("skipping non-regular file %q", listed)
	}
	st.entries = append(st.entries, e)
	return nil
}

// sendFileList writes the file list in rsync wire format: entries, end marker, id lists, and the I/O errors wherever the protocol version puts them (upstream send_file_list).
func (st *transferState) sendFileList() error {
	fw := protocol.NewFlistWriter(st.out, st.ver, st.varint)
	fw.SetPreserveUID(st.req.uid)
	fw.SetPreserveGID(st.req.gid)
	fw.SetPreserveDevices(st.req.devices)
	fw.SetPreserveSpecials(st.req.specials)
	fw.SetPreserveLinks(st.req.links)
	fw.SetPreserveHardlinks(st.req.hardLinks)
	fw.SetID0Names(st.id0Names)
	fw.SetSafeFlist(st.safeFlist)

	for _, e := range st.entries {
		we := &protocol.FlistEntry{
			Name:         e.name,
			Mode:         modeToWire(e.mode),
			Size:         e.size,
			Mtime:        e.modTime.Unix(),
			ModNsec:      int32(e.modTime.Nanosecond()),
			LinkTarget:   e.linkTarget,
			UID:          int32(e.stat.uid),
			GID:          int32(e.stat.gid),
			Dev:          e.stat.dev,
			Ino:          e.stat.ino,
			Nlink:        e.stat.nlink,
			TopDir:       e.topDir,
			NoContentDir: e.noContent,
		}
		if err := fw.WriteEntry(we); err != nil {
			return fmt.Errorf("write flist entry %q: %w", e.name, err)
		}
	}

	ioError := st.ioError
	if st.req.ignoreErrors {
		ioError = 0
	}
	if err := fw.WriteEndMarker(ioError); err != nil {
		return fmt.Errorf("write flist end marker: %w", err)
	}
	if !st.req.numericIDs {
		if err := fw.WriteIDLists(); err != nil {
			return fmt.Errorf("write id lists: %w", err)
		}
	}
	if err := fw.WriteIOErrorTrailer(ioError); err != nil {
		return fmt.Errorf("write io_error trailer: %w", err)
	}
	// protocol 30 without a safe file list has no room for the errors in the list itself
	if ioError != 0 && st.ver == 30 && !st.varint && !st.safeFlist {
		if err := st.sendIOError(ioError); err != nil {
			return err
		}
	}
	return st.flush()
}

// sendIOError sends the I/O error bits as a message (protocol 30 and up).
func (st *transferState) sendIOError(ioError int) error {
	return st.mw.SendMsg(mux.MsgIOError, binary.LittleEndian.AppendUint32(nil, uint32(ioError)))
}

// flistNameCmp compares two flist names the way f_name_cmp (flist.c) does.  Names are compared component by component.  A component that continues the path (a directory component) compares with an implied trailing slash, so a directory sorts immediately before its contents.
// From proto 29 on, final directory components carry the implied slash as well, a non-directory component sorts before a directory component at the same position regardless of name, and the top directory "." -- which upstream compares as a nameless non-directory -- sorts before everything.  Below proto 29 there is no type priority and final components carry no implied slash, so "." sorts by its literal name.
func flistNameCmp(nameA string, dirA bool, nameB string, dirB bool, version int) int {
	compsA := strings.Split(nameA, "/")
	compsB := strings.Split(nameB, "/")

	for i := 0; i < len(compsA) || i < len(compsB); i++ {
		if i >= len(compsA) {
			return -1 // A is an ancestor directory of B
		}
		if i >= len(compsB) {
			return 1
		}
		a, b := compsA[i], compsB[i]

		if version < 29 {
			// only path-continuing components get an implied slash
			if i < len(compsA)-1 {
				a += "/"
			}
			if i < len(compsB)-1 {
				b += "/"
			}
			if c := strings.Compare(a, b); c != 0 {
				return c
			}
			continue
		}

		aDir := i < len(compsA)-1 || dirA
		bDir := i < len(compsB)-1 || dirB

		// the "." directory sorts before any other entry
		if a == "." && aDir {
			if b == "." && bDir {
				return 0
			}
			return -1
		}
		if b == "." && bDir {
			return 1
		}
		if aDir != bDir {
			// type priority: non-directory before directory
			if aDir {
				return 1
			}
			return -1
		}
		if aDir {
			// directory components (intermediate or final) compare with their implied trailing slashes; an equal pair falls through to the next component
			if c := strings.Compare(a+"/", b+"/"); c != 0 {
				return c
			}
			continue
		}
		return strings.Compare(a, b)
	}
	return 0
}

// modeToWire converts fs.FileMode to the raw wire mode (S_IFDIR | 0755, etc).
func modeToWire(mode fs.FileMode) uint32 {
	wire := uint32(mode.Perm())
	for bit, flag := range map[uint32]fs.FileMode{0o4000: fs.ModeSetuid, 0o2000: fs.ModeSetgid, 0o1000: fs.ModeSticky} {
		if mode&flag != 0 {
			wire |= bit
		}
	}
	switch {
	case mode.IsDir():
		wire |= 0o040000 // S_IFDIR
	case mode.Type() == fs.ModeSymlink:
		wire |= 0o120000 // S_IFLNK
	default:
		wire |= 0o100000 // S_IFREG
	}
	return wire
}
