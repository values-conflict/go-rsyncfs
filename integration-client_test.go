package rsyncfs

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// awkwardNames are files whose names mean something to the daemon's argument handling unless they are escaped.  The module they live in is called [testModule].
var awkwardNames = []string{
	"star*", "starfish", "ques?", "quest", "br[ack]et", "bra", "back\\slash", "backslash", "back\\*", "[", "]", "[!]", "{a,b}",
	"with space", " leading space", "trailing space ", "m m/looks like two", "x m/m/y", "-dash", "--sender", ".hidden", "~tilde",
	"$var ;'\"&|<>()!#`", "über", "[*]/?/leaf", "line\nbreak",
}

// clientFixture builds an on-disk module with a bit of everything.
func clientFixture(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	files := map[string][]byte{
		"hello.txt":         []byte("hello\n"),
		"empty":             nil,
		"big":               boundaryFiles()["f262144"],
		"block":             boundaryFiles()["f60"],
		"sub/inner.txt":     []byte("inner\n"),
		"sub/deep/leaf.txt": []byte("leaf\n"),
	}
	for _, name := range awkwardNames {
		files[name] = []byte("the content of " + name)
	}
	writeFiles(t, src, files, old)
	if err := os.Mkdir(filepath.Join(src, "emptydir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for name, target := range map[string]string{"link": "hello.txt", "dirlink": "sub/deep", "sub/deep/up": "../inner.txt"} {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
	}
	if err := os.Chmod(filepath.Join(src, "hello.txt"), 0o750|os.ModeSetgid); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return src
}

// TestIntegration_ClientTree reads a real daemon's module through our Client and compares everything with the directory it serves.
func TestIntegration_ClientTree(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := clientFixture(t)
	config := writeDaemonConfig(t, src)

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			version := peer.protocol
			if version == 0 {
				version, _ = daemonProtoVersionFor(t, peer.bin)
			}
			c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: socketDaemon(t, peer.bin, config)}

			t.Run("every entry", func(t *testing.T) {
				err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					rel, _ := filepath.Rel(src, p)
					name := filepath.ToSlash(rel)
					if peer.name == "rsync_2.6.0" && strings.HasPrefix(name, "-") {
						return nil // see query.args
					}
					if version < 30 && strings.Contains(name, "\n") {
						return nil // the arguments are newline-delimited
					}
					want, err := d.Info()
					if err != nil {
						return err
					}
					got, err := c.Lstat(name)
					if err != nil {
						t.Errorf("Lstat(%q): %v", name, err)
						return nil
					}
					// sub-second times only travel from protocol 31 on
					if got.Name() != want.Name() && name != "." || got.Mode() != want.Mode() || got.ModTime().Unix() != want.ModTime().Unix() {
						t.Errorf("Lstat(%q) = %q %v %v; want %q %v %v", name, got.Name(), got.Mode(), got.ModTime(), want.Name(), want.Mode(), want.ModTime())
					}
					switch {
					case want.Mode().IsRegular():
						data, err := os.ReadFile(p)
						if err != nil {
							return err
						}
						if read, err := fs.ReadFile(c, name); err != nil || !bytes.Equal(read, data) {
							t.Errorf("ReadFile(%q) = %d bytes, %v; want %d", name, len(read), err, len(data))
						}
					case want.Mode()&fs.ModeSymlink != 0:
						target, err := os.Readlink(p)
						if err != nil {
							return err
						}
						if read, err := c.ReadLink(name); err != nil || read != target {
							t.Errorf("ReadLink(%q) = %q, %v; want %q", name, read, err, target)
						}
					case want.IsDir():
						onDisk, err := os.ReadDir(p)
						if err != nil {
							return err
						}
						listed, err := c.ReadDir(name)
						if err != nil {
							t.Errorf("ReadDir(%q): %v", name, err)
						}
						if got, want := entryNames(listed), entryNames(onDisk); !slices.Equal(got, want) {
							t.Errorf("ReadDir(%q) = %q, want %q", name, got, want)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
			})

			t.Run("fstest", func(t *testing.T) {
				// TestFS refuses names holding a backslash, and a newline cannot be asked for below protocol 30, so it gets a tree without them
				plain := t.TempDir()
				writeFiles(t, plain, map[string][]byte{"a": []byte("a"), "d/b": []byte("b"), "d/e/f": boundaryFiles()["f7000"], "[*]/?/leaf": []byte("x")}, time.Unix(1e9, 0))
				if err := os.Symlink("d/e", filepath.Join(plain, "l")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				pc := &Client{Module: testModule, Greeting: c.Greeting, Dial: socketDaemon(t, peer.bin, writeDaemonConfig(t, plain))}
				if err := fstest.TestFS(pc, "a", "d/b", "d/e/f", "[*]/?/leaf", "l"); err != nil {
					t.Error(err)
				}
			})

			t.Run("links", func(t *testing.T) {
				for name, want := range map[string]string{"link": "hello\n", "dirlink/leaf.txt": "leaf\n", "dirlink/up": "inner\n"} {
					if got, err := fs.ReadFile(c, name); err != nil || string(got) != want {
						t.Errorf("ReadFile(%q) = %q, %v; want %q", name, got, err, want)
					}
				}
			})

			t.Run("missing", func(t *testing.T) {
				for _, name := range []string{"nope", "sub/nope", "nope/x", "hello.txt/x", "zz*"} {
					if _, err := c.Open(name); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("Open(%q) error = %v, want ErrNotExist", name, err)
					}
					if _, err := c.ReadDir(name); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("ReadDir(%q) error = %v, want ErrNotExist", name, err)
					}
				}
			})
		})
	}
}

// entryNames returns the names of entries, sorted.
func entryNames(entries []fs.DirEntry) []string {
	var names []string
	for _, e := range entries {
		// a name which cannot be requested below protocol 30 is still listed there
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// TestIntegration_ClientRoot browses a real daemon's modules in root mode, past a message of the day.
func TestIntegration_ClientRoot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	alpha, beta, hidden := t.TempDir(), t.TempDir(), t.TempDir()
	writeFiles(t, alpha, map[string][]byte{"a": []byte("alpha")}, time.Unix(1e9, 0))
	writeFiles(t, beta, map[string][]byte{"dir/b": []byte("beta")}, time.Unix(1e9, 0))
	writeFiles(t, hidden, map[string][]byte{"h": []byte("hidden")}, time.Unix(1e9, 0))
	dir := t.TempDir()
	motd := filepath.Join(dir, "motd")
	config := filepath.Join(dir, "rsyncd.conf")
	writeFiles(t, dir, map[string][]byte{
		"motd":        []byte("Welcome!\n\n  This server is for testing.\n"),
		"rsyncd.conf": fmt.Appendf(nil, "use chroot = no\nlog file = %s/log\nmotd file = %s\n[alpha]\npath = %s\ncomment = the first one\n[beta]\npath = %s\n[unlisted]\npath = %s\nlist = no\n", dir, motd, alpha, beta, hidden),
	}, time.Unix(1e9, 0))

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			c := &Client{Greeting: protocol.Greeting{Version: peer.protocol}, Dial: socketDaemon(t, peer.bin, config)}
			const link = ".alpha\tthe first one"
			entries, err := c.ReadDir(".")
			if err != nil {
				t.Fatalf("ReadDir: %v", err)
			}
			if got, want := entryNames(entries), []string{link, ".beta\t", "alpha", "beta"}; !slices.Equal(got, want) {
				t.Errorf("root = %q, want %q", got, want)
			}
			if err := fstest.TestFS(c, "alpha/a", "beta/dir/b", link); err != nil {
				t.Error(err)
			}
			// a module which is not listed is there all the same
			if got, err := fs.ReadFile(c, "unlisted/h"); err != nil || string(got) != "hidden" {
				t.Errorf("ReadFile(unlisted/h) = %q, %v", got, err)
			}
			if _, err := c.Open("nope/x"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Open under a missing module = %v, want ErrNotExist", err)
			}
		})
	}
}
