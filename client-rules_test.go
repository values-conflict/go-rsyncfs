package rsyncfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestQueryRules(t *testing.T) {
	for _, tc := range []struct {
		q    query
		want []string
	}{
		{query{path: "-a"}, []string{"+ /-a", "- *"}},
		{query{path: "-a/b c"}, []string{"+ /-a", "+ /-a/b c", "- *"}},
		{query{path: "-a/b", contents: true}, []string{"+ /-a", "+ /-a/b", "+ /-a/b/*", "- *"}},
		// a backslash is literal until there is a wildcard in the pattern
		{query{path: `-a\b`}, []string{`+ /-a\b`, "- *"}},
		{query{path: `-a\b`, contents: true}, []string{`+ /-a\b`, `+ /-a[\\]b/*`, "- *"}},
		{query{path: `-*?[]\`}, []string{`+ /-[*][?][[]][\\]`, "- *"}},
	} {
		if got := tc.q.rules(); !slices.Equal(got, tc.want) {
			t.Errorf("%+v rules = %q, want %q", tc.q, got, tc.want)
		}
	}
}

func TestQueryRulesAllow(t *testing.T) {
	entry, contents := query{path: "-a/b"}, query{path: "-a/b", contents: true}
	for name, want := range map[string][2]bool{
		".":        {true, true},
		"-a":       {true, true},
		"-a/b":     {true, true},
		"-a/b/c":   {false, true},
		"-a/b/c/d": {false, false},
		"-a/b/..":  {false, false},
		"-a/b/.":   {false, false},
		"-a/b/":    {false, false},
		"-a/c":     {false, false},
		"-a/bb":    {false, false},
		"-":        {false, false},
		"":         {false, false},
		"..":       {false, false},
		"other":    {false, false},
	} {
		if got := [2]bool{entry.rulesAllow(name), contents.rulesAllow(name)}; got != want {
			t.Errorf("rulesAllow(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestClientDashNamesFromOwnServer checks that a [Server] pinned to an old protocol is not taken for an old release, since it does not serve filter rules.
func TestClientDashNamesFromOwnServer(t *testing.T) {
	for _, version := range []int{20, 27, 29} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := NewServer(&ServerModule{Name: "m", FS: testTree()})
				if err != nil {
					t.Fatalf("NewServer: %v", err)
				}
				s.Greeting = protocol.Greeting{Version: version}
				dial, _ := dialServer(t, s)
				c := &Client{Module: "m", Dial: dial}
				if got, err := fs.ReadFile(c, "-dash"); err != nil || string(got) != "dash" {
					t.Errorf("ReadFile = %q, %v", got, err)
				}
			})
		})
	}
}

// bareGreeting makes a daemon look like a release from before rsync 3.0, by trimming its greeting to the version being spoken.
type bareGreeting struct {
	io.ReadWriteCloser
	version int
	r       io.Reader
}

func (c *bareGreeting) Read(p []byte) (int, error) {
	if c.r == nil {
		if _, err := readLine(c.ReadWriteCloser); err != nil {
			return 0, err
		}
		c.r = io.MultiReader(strings.NewReader("@RSYNCD: "+strconv.Itoa(c.version)+"\n"), c.ReadWriteCloser)
	}
	return c.r.Read(p)
}

// oldReleaseClients returns a Client of config for each daemon which is, or can be made to look like, a release from before rsync 3.0.
func oldReleaseClients(t *testing.T, config string) map[string]*Client {
	t.Helper()
	clients := map[string]*Client{}
	for _, peer := range rsyncPeers(t) {
		c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}}
		dial := socketDaemon(t, peer.bin, config)
		switch {
		case peer.name == "rsync_2.6.0":
			c.Dial = dial
		case peer.protocol != 0 && peer.protocol < 30:
			c.Dial = func(module string) (io.ReadWriteCloser, error) {
				conn, err := dial(module)
				if err != nil {
					return nil, err
				}
				return &bareGreeting{ReadWriteCloser: conn, version: peer.protocol}, nil
			}
		default:
			continue
		}
		clients[peer.name] = c
	}
	return clients
}

// TestIntegration_ClientDashNames reads top-level names beginning with "-" from daemons of releases which cannot be asked for them by name.
func TestIntegration_ClientDashNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	files := map[string][]byte{
		"plain": []byte("plain"), "sub/-nested": []byte("nested"), "-big": boundaryFiles()["f262144"],
		"-d/inner": []byte("inner"), "-d/sub/deeper": []byte("deeper"), "-d/sub/more/most": []byte("most"),
	}
	for _, name := range []string{
		"-dash", "--sender", "--remove-sent-files", "--write-batch=x", "-", "-w*ld", "-wild", "-[x]", "-x", "-q?", "-qq",
		`-back\slash`, `-back\*`, "- spaced ", "-new\nline", "-$;'\"&|", "-über", "-.", "-..", "-+ /plain",
	} {
		files[name] = []byte("the content of " + name)
	}
	writeFiles(t, src, files, time.Unix(1e9, 0))
	for _, dir := range []string{"-empty", "unrelated"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"-ln": "-d", "-chain": "-ln", "-lf": "-dash", "-up": "sub", "-root": ".", "-d/back": "../plain",
		"-out": "../outside", "-abs": "/etc", "-loop": "-loop", "-dangling": "nowhere", "plainly": "-d",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	// nothing which was not asked for is even opened
	locked := filepath.Join(src, "unrelated")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	// TestFS refuses names holding a backslash
	plain := t.TempDir()
	writeFiles(t, plain, map[string][]byte{"-a": []byte("a"), "-d/-b": []byte("b"), "-d/e/f": boundaryFiles()["f7000"], "-[*]/-?/leaf": []byte("x")}, time.Unix(1e9, 0))
	if err := os.Symlink("-d/e", filepath.Join(plain, "-l")); err != nil {
		t.Fatal(err)
	}
	plainClients := oldReleaseClients(t, writeDaemonConfig(t, plain))

	for name, c := range oldReleaseClients(t, writeDaemonConfig(t, src)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("every entry", func(t *testing.T) {
				err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
					if p == locked {
						return fs.SkipDir
					}
					if err != nil {
						return err
					}
					rel, _ := filepath.Rel(src, p)
					path := filepath.ToSlash(rel)
					if !strings.HasPrefix(path, "-") {
						return nil
					}
					want, err := d.Info()
					if err != nil {
						return err
					}
					got, err := c.Lstat(path)
					if err != nil {
						t.Errorf("Lstat(%q): %v", path, err)
						return nil
					}
					if got.Name() != want.Name() || got.Mode() != want.Mode() || got.ModTime().Unix() != want.ModTime().Unix() {
						t.Errorf("Lstat(%q) = %q %v %v; want %q %v %v", path, got.Name(), got.Mode(), got.ModTime(), want.Name(), want.Mode(), want.ModTime())
					}
					switch {
					case want.Mode().IsRegular():
						if read, err := fs.ReadFile(c, path); err != nil || !bytes.Equal(read, files[path]) {
							t.Errorf("ReadFile(%q) = %.40q, %v", path, read, err)
						}
					case want.Mode()&fs.ModeSymlink != 0:
						if target, err := c.ReadLink(path); err != nil || target != links[path] {
							t.Errorf("ReadLink(%q) = %q, %v; want %q", path, target, err, links[path])
						}
					case want.IsDir():
						onDisk, err := os.ReadDir(p)
						if err != nil {
							return err
						}
						listed, err := c.ReadDir(path)
						// no I/O error: the unreadable directory next door is not looked at
						if err != nil || !slices.Equal(entryNames(listed), entryNames(onDisk)) {
							t.Errorf("ReadDir(%q) = %q, %v; want %q", path, entryNames(listed), err, entryNames(onDisk))
						}
					}
					return nil
				})
				if err != nil {
					t.Fatalf("walk: %v", err)
				}
			})

			t.Run("through links", func(t *testing.T) {
				for path, want := range map[string]string{
					"-ln/inner": "inner", "-chain/sub/deeper": "deeper", "-up/-nested": "nested", "-root/plain": "plain",
					"-root/--sender": "the content of --sender", "-d/back": "plain", "-lf": "the content of -dash", "plainly/inner": "inner",
				} {
					if got, err := fs.ReadFile(c, path); err != nil || string(got) != want {
						t.Errorf("ReadFile(%q) = %q, %v; want %q", path, got, err, want)
					}
				}
				for _, path := range []string{"-ln", "-chain"} {
					if listed, err := c.ReadDir(path); err != nil || !slices.Equal(entryNames(listed), []string{"back", "inner", "sub"}) {
						t.Errorf("ReadDir(%q) = %q, %v", path, entryNames(listed), err)
					}
				}
				if listed, err := c.ReadDir("-empty"); err != nil || len(listed) != 0 {
					t.Errorf("ReadDir(-empty) = %q, %v", entryNames(listed), err)
				}
			})

			t.Run("errors", func(t *testing.T) {
				for _, path := range []string{"-missing", "-d/missing", "-missing/x", "-dash/child", "-w?ld", "-d/*"} {
					if _, err := c.Open(path); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrIncompleteList) {
						t.Errorf("Open(%q) error = %v, want only ErrNotExist", path, err)
					}
					if _, err := c.ReadDir(path); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("ReadDir(%q) error = %v, want ErrNotExist", path, err)
					}
				}
				// what a link leads to is asked for by name, and 2.6.0 counts any missing name as an I/O error
				if _, err := c.Open("-dangling"); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Open(-dangling) error = %v, want ErrNotExist", err)
				}
				if _, err := c.ReadDir("-dash"); !errors.Is(err, syscall.ENOTDIR) {
					t.Errorf("ReadDir of a file = %v, want ENOTDIR", err)
				}
				for path, want := range map[string]error{"-out": errOutsideModule, "-abs/passwd": errOutsideModule, "-loop/x": errTooManyLinks} {
					if _, err := c.Open(path); !errors.Is(err, want) {
						t.Errorf("Open(%q) error = %v, want %v", path, err, want)
					}
				}
			})

			t.Run("fstest", func(t *testing.T) {
				if err := fstest.TestFS(plainClients[name], "-a", "-d/-b", "-d/e/f", "-[*]/-?/leaf", "-l"); err != nil {
					t.Error(err)
				}
			})
		})
	}
}
