package rsyncfs

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// errTooManyLinks reports a chain of symbolic links which is too long to be anything but a loop.
var errTooManyLinks error = syscall.ELOOP

// Open implements [fs.FS]: it opens the named file or directory, following symbolic links.  The data of a regular file streams from the connection as it is read; see [Client] for what that means for verification.
func (c *Client) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if c.Module == "" {
		return c.openRoot(name)
	}
	f, err := c.open(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

// open opens the module path name.
func (c *Client) open(name string) (fs.File, error) {
	display := path.Base(name)
	if name == "." {
		// the root is only listed as part of its contents, so there is no cheaper question
		entries, incomplete, err := c.list(query{path: ".", contents: true})
		if err != nil {
			return nil, err
		}
		root := findEntry(entries, ".")
		if root == nil {
			return nil, errors.Join(fs.ErrNotExist, incomplete)
		}
		return &dirFile{info: entryInfo(display, root), load: func() ([]fs.DirEntry, error) {
			return dirEntries(name, entries, incomplete)
		}}, nil
	}

	at := name
	for links := 0; ; links++ {
		f, link, err := c.openEntry(at, display)
		if err != nil || link == nil {
			return f, err
		}
		if links >= maxLinks {
			return nil, errTooManyLinks
		}
		if at, err = c.linkTarget(at, link); err != nil {
			return nil, err
		}
	}
}

// openEntry opens the entry at the module path at, naming it display.  A symbolic link is not opened but returned.
func (c *Client) openEntry(at, display string) (f fs.File, link *protocol.FlistEntry, err error) {
	if at == "." {
		f, err := c.open(at)
		if dir, ok := f.(*dirFile); ok {
			dir.info.name = display
		}
		return f, nil, err
	}
	q := query{path: at}
	s, err := c.connect(q)
	if err != nil {
		return nil, nil, err
	}
	entries, incomplete, err := s.readList(q)
	if err != nil {
		s.close()
		return nil, nil, err
	}
	if len(entries) != 1 {
		s.close()
		if len(entries) > 1 {
			return nil, nil, errors.New("daemon listed one name more than once")
		}
		return nil, nil, errors.Join(fs.ErrNotExist, incomplete)
	}
	e := entries[0]
	info := entryInfo(display, e)
	switch {
	case wireModeIsSymlink(e.Mode):
		s.end()
		return nil, e, nil
	case wireModeIsDir(e.Mode):
		s.end()
		return &dirFile{info: info, load: func() ([]fs.DirEntry, error) { return c.ReadDir(at) }}, nil, nil
	case !info.mode.IsRegular():
		s.end()
		return &specialFile{info: info}, nil, nil
	}
	file, err := newFile(s, info, at)
	if err != nil {
		s.close()
		return nil, nil, err
	}
	return file, nil, nil
}

// Stat implements [fs.StatFS]: it describes the named entry, following symbolic links.
func (c *Client) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	if c.Module == "" {
		return c.statRoot(name)
	}
	_, e, err := c.follow("stat", name)
	if err != nil {
		return nil, err
	}
	return entryInfo(path.Base(name), e), nil
}

// ReadDir implements [fs.ReadDirFS]: it lists the named directory, sorted by name.  When the daemon reports that entries may be missing, those it did list are returned along with an error wrapping [ErrIncompleteList].
func (c *Client) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if c.Module == "" {
		return c.readDirRoot(name)
	}
	entries, incomplete, err := c.list(query{path: name, contents: true})
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	if findEntry(entries, ".") == nil {
		// the daemon listed nothing at all: find out why
		_, e, err := c.follow("readdir", name)
		switch {
		case err != nil:
			return nil, err
		case !wireModeIsDir(e.Mode):
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: syscall.ENOTDIR}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.Join(fs.ErrNotExist, incomplete)}
	}
	return dirEntries(name, entries, incomplete)
}

// dirEntries turns the listing of the directory name into its sorted entries.
func dirEntries(name string, entries []*protocol.FlistEntry, incomplete error) ([]fs.DirEntry, error) {
	var list []fs.DirEntry
	for _, e := range entries {
		if e.Name != "." {
			list = append(list, fs.FileInfoToDirEntry(entryInfo(e.Name, e)))
		}
	}
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	if incomplete != nil {
		return list, &fs.PathError{Op: "readdir", Path: name, Err: incomplete}
	}
	return list, nil
}

// Lstat implements [fs.ReadLinkFS]: it describes the named entry without following a final symbolic link.
func (c *Client) Lstat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrInvalid}
	}
	if c.Module == "" {
		return c.lstatRoot(name)
	}
	e, err := c.lstat("lstat", name)
	if err != nil {
		return nil, err
	}
	return entryInfo(path.Base(name), e), nil
}

// ReadLink implements [fs.ReadLinkFS]: it returns the target of the named symbolic link.
func (c *Client) ReadLink(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	if c.Module == "" {
		return c.readLinkRoot(name)
	}
	e, err := c.lstat("readlink", name)
	if err != nil {
		return "", err
	}
	if !wireModeIsSymlink(e.Mode) {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	return e.LinkTarget, nil
}
