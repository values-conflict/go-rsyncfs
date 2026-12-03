package rsyncfs

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// In root mode (an empty [Client.Module]) the modules are top-level directories.  So that a module's comment survives the trip through [fs.FS], each module with one that can be part of a file name also appears as a symbolic link named ".<module>\t<comment>" which points at it: hidden by default, in the shape of the "#list" line, and openable.

// modules asks the daemon for its module list, keeping the modules which can be named here.
func (c *Client) modules() ([]protocol.ModuleInfo, error) {
	s, err := c.dial("")
	if err != nil {
		return nil, err
	}
	defer s.close()
	if err := protocol.WriteModuleRequest(s.conn, "#list"); err != nil {
		return nil, fmt.Errorf("send #list: %w", err)
	}
	listed, err := protocol.ReadModuleList(s.conn, s.version)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	return slices.DeleteFunc(listed, func(m protocol.ModuleInfo) bool {
		unusable := !validModuleName(m.Name) || seen[m.Name]
		seen[m.Name] = true
		return unusable
	}), nil
}

// commentLink returns the name of the symbolic link carrying m's comment, if it can have one.
func commentLink(m protocol.ModuleInfo) (string, bool) {
	name := "." + m.Name + "\t" + m.Comment
	return name, fs.ValidPath(name) && !strings.ContainsAny(name, "/\x00")
}

// isCommentLink reports whether a top-level name has the shape of a comment link; no module name holds a tab.
func isCommentLink(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, "\t")
}

// rootName is where a root-mode name leads.
type rootName struct {
	module *Client // a client for the module
	path   string  // within the module, "." for the module itself
	link   bool    // the name is a comment link itself, rather than something beyond it
}

// route finds the module a name other than "." belongs to, going through a leading comment link.
func (c *Client) route(name string) (rootName, error) {
	first, rest, _ := strings.Cut(name, "/")
	r := rootName{path: rest}
	if rest == "" {
		r.path = "."
	}
	if isCommentLink(first) {
		modules, err := c.modules()
		if err != nil {
			return r, err
		}
		i := slices.IndexFunc(modules, func(m protocol.ModuleInfo) bool {
			link, ok := commentLink(m)
			return ok && link == first
		})
		if i < 0 {
			return r, fs.ErrNotExist
		}
		r.link = rest == ""
		first = modules[i].Name
	}
	if !validModuleName(first) {
		return r, fs.ErrNotExist
	}
	module := *c
	module.Module = first
	r.module = &module
	return r, nil
}

// exists checks that the module is there to be had.
func (r rootName) exists() error {
	_, err := r.module.lstat("stat", ".")
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// moduleInfo describes a module's directory, or the root.  These are made up: asking every module for the truth would take a connection, and perhaps a password, for each.
func moduleInfo(name string) *fileInfo {
	return &fileInfo{name: name, mode: fs.ModeDir | 0o555}
}

func commentLinkInfo(name, module string) *fileInfo {
	return &fileInfo{name: name, mode: fs.ModeSymlink | 0o777, size: int64(len(module))}
}

// rootEntries lists the root.
func (c *Client) rootEntries() ([]fs.DirEntry, error) {
	modules, err := c.modules()
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: ".", Err: err}
	}
	var entries []fs.DirEntry
	for _, m := range modules {
		entries = append(entries, fs.FileInfoToDirEntry(moduleInfo(m.Name)))
		if link, ok := commentLink(m); ok {
			entries = append(entries, fs.FileInfoToDirEntry(commentLinkInfo(link, m.Name)))
		}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

func (c *Client) openRoot(name string) (fs.File, error) {
	if name == "." {
		return &dirFile{info: moduleInfo("."), load: c.rootEntries}, nil
	}
	r, err := c.route(name)
	if err == nil && r.path == "." {
		if err = r.exists(); err == nil {
			return &dirFile{info: moduleInfo(path.Base(name)), load: func() ([]fs.DirEntry, error) {
				entries, err := r.module.ReadDir(".")
				return entries, renamed(err, name)
			}}, nil
		}
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	f, err := r.module.Open(r.path)
	return f, renamed(err, name)
}

func (c *Client) statRoot(name string) (fs.FileInfo, error) {
	if name == "." {
		return moduleInfo("."), nil
	}
	r, err := c.route(name)
	if err == nil && r.path == "." {
		if err = r.exists(); err == nil {
			return moduleInfo(path.Base(name)), nil
		}
	}
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	info, err := r.module.Stat(r.path)
	return info, renamed(err, name)
}

func (c *Client) lstatRoot(name string) (fs.FileInfo, error) {
	if name == "." {
		return moduleInfo("."), nil
	}
	r, err := c.route(name)
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	if r.link {
		return commentLinkInfo(name, r.module.Module), nil
	}
	if r.path == "." {
		return c.statRoot(name)
	}
	info, err := r.module.Lstat(r.path)
	return info, renamed(err, name)
}

func (c *Client) readDirRoot(name string) ([]fs.DirEntry, error) {
	if name == "." {
		return c.rootEntries()
	}
	r, err := c.route(name)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	entries, err := r.module.ReadDir(r.path)
	return entries, renamed(err, name)
}

func (c *Client) readLinkRoot(name string) (string, error) {
	if name == "." {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	r, err := c.route(name)
	if err != nil {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: err}
	}
	if r.link {
		return r.module.Module, nil
	}
	if r.path == "." {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	target, err := r.module.ReadLink(r.path)
	return target, renamed(err, name)
}
