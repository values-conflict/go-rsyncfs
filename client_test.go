package rsyncfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// dialServer returns a Client.Dial which serves every connection from s in memory, and a count of the connections made.  The test does not end until they have all been served.
func dialServer(t *testing.T, s *Server) (func(string) (io.ReadWriteCloser, error), *atomic.Int32) {
	t.Helper()
	var (
		wg    sync.WaitGroup
		dials atomic.Int32
	)
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server connections did not end")
		}
	})
	return func(string) (io.ReadWriteCloser, error) {
		dials.Add(1)
		server, client := BufPipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer server.Close()
			_ = s.HandleConnection(server) // a client may well hang up early
		}()
		return client, nil
	}, &dials
}

// dialOnce is a Client.Dial for a single ready-made connection.
func dialOnce(conn io.ReadWriteCloser) func(string) (io.ReadWriteCloser, error) {
	return func(string) (io.ReadWriteCloser, error) {
		if conn == nil {
			return nil, errors.New("already used")
		}
		c := conn
		conn = nil
		return c, nil
	}
}

var treeTime = time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)

// testTree is a module with the things a filesystem client has to cope with.
func testTree() fstest.MapFS {
	file := func(data string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(data), Mode: 0o644, ModTime: treeTime}
	}
	dir := &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: treeTime}
	link := func(target string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(target), Mode: fs.ModeSymlink | 0o777, ModTime: treeTime}
	}
	m := fstest.MapFS{
		".":                  dir,
		"hello.txt":          file("hello\n"),
		"empty":              file(""),
		"big":                file(strings.Repeat("0123456789abcdef", 20000)),
		"setuid":             {Data: []byte("x"), Mode: fs.ModeSetuid | 0o755, ModTime: treeTime},
		"sub":                dir,
		"sub/inner.txt":      file("inner\n"),
		"sub/deep":           dir,
		"sub/deep/leaf.txt":  file("leaf\n"),
		"emptydir":           dir,
		"link":               link("hello.txt"),
		"dirlink":            link("sub/deep"),
		"sub/deep/up":        link("../inner.txt"),
		"chain":              link("link"),
		"absolute":           link("/etc/passwd"),
		"escape":             link("../outside"),
		"loop":               link("loop"),
		"dangling":           link("nowhere"),
		"star*":              file("star"),
		"starfish":           file("fish"),
		"ques?":              file("ques"),
		"br[ack]et":          file("bracket"),
		"back\\slash":        file("backslash"),
		"with space":         file("space"),
		"m m/looks like two": file("two"),
		"-dash":              file("dash"),
		".hidden":            file("hidden"),
		"$var ;'\"&":         file("shell"),
		"über":               file("utf8"),
		"[*]/?/leaf":         file("odd directories"),
		"newline\nname":      file("newline"),
	}
	m["m m"] = dir
	m["[*]"] = dir
	m["[*]/?"] = dir
	return m
}

// treeClient returns a module-mode client for [testTree].  The module name is one which a path in the tree could be mistaken for.
func treeClient(t *testing.T, version int) (*Client, *atomic.Int32) {
	t.Helper()
	s, err := NewServer(&ServerModule{Name: "m", Comment: "the tree", FS: testTree()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	dial, dials := dialServer(t, s)
	return &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial}, dials
}

func TestClientReadsEveryName(t *testing.T) {
	for _, version := range []int{20, 27, 28, 29, 30, 33} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			c, _ := treeClient(t, version)
			for name, f := range testTree() {
				if !f.Mode.IsRegular() {
					continue
				}
				// below protocol 30 the arguments are newline-delimited
				if version < 30 && strings.Contains(name, "\n") {
					if _, err := c.Open(name); !errors.Is(err, fs.ErrInvalid) {
						t.Errorf("Open(%q) error = %v, want ErrInvalid", name, err)
					}
					continue
				}
				got, err := fs.ReadFile(c, name)
				if err != nil || !bytes.Equal(got, f.Data) {
					t.Errorf("ReadFile(%q) = %d bytes, %v; want %q", name, len(got), err, f.Data[:min(len(f.Data), 20)])
				}
			}
		})
	}
}

func TestClientTestFS(t *testing.T) {
	for _, version := range []int{20, 27, 28, 29, 30, 33} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			sub := testTree()
			// TestFS follows every link it finds, and cannot name a newline below protocol 30 (and itself rejects names holding a backslash)
			for _, name := range []string{"absolute", "escape", "loop", "dangling", "back\\slash"} {
				delete(sub, name)
			}
			if version < 30 {
				delete(sub, "newline\nname")
			}
			s, err := NewServer(&ServerModule{Name: "m", FS: sub})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			dial, _ := dialServer(t, s)
			c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial}
			if err := fstest.TestFS(c, "hello.txt", "sub/deep/leaf.txt", "dirlink", "link", "emptydir", "[*]/?/leaf"); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestClientRootTestFS(t *testing.T) {
	s, err := NewServer(
		&ServerModule{Name: "alpha", Comment: "the first", FS: fstest.MapFS{"a": {Data: []byte("a"), ModTime: treeTime}}},
		&ServerModule{Name: "beta", Comment: "", FS: fstest.MapFS{"dir/b": {Data: []byte("b"), ModTime: treeTime}}},
		&ServerModule{Name: "gamma", Comment: "and/or", FS: fstest.MapFS{}},
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	dial, _ := dialServer(t, s)
	c := &Client{Dial: dial}

	entries, err := fs.ReadDir(c, ".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// a comment holding a "/" cannot be part of a name
	if want := []string{".alpha\tthe first", ".beta\t", "alpha", "beta", "gamma"}; !slices.Equal(names, want) {
		t.Fatalf("root = %q, want %q", names, want)
	}

	const link = ".alpha\tthe first"
	if info, err := c.Lstat(link); err != nil || info.Mode().Type() != fs.ModeSymlink {
		t.Errorf("Lstat(comment link) = %v, %v", info, err)
	}
	if target, err := c.ReadLink(link); err != nil || target != "alpha" {
		t.Errorf("ReadLink(comment link) = %q, %v", target, err)
	}
	if info, err := c.Stat(link); err != nil || !info.IsDir() {
		t.Errorf("Stat(comment link) = %v, %v", info, err)
	}
	if got, err := fs.ReadFile(c, link+"/a"); err != nil || string(got) != "a" {
		t.Errorf("ReadFile through comment link = %q, %v", got, err)
	}
	for _, name := range []string{"nope", "nope/x", ".alpha\twrong comment", "alpha/nope"} {
		_, openErr := c.Open(name)
		_, lstatErr := c.Lstat(name)
		_, readDirErr := c.ReadDir(name)
		for op, err := range map[string]error{"Open": openErr, "Lstat": lstatErr, "ReadDir": readDirErr} {
			var pathErr *fs.PathError
			if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pathErr) || pathErr.Path != name {
				t.Errorf("%s(%q) error = %v, want a PathError for it wrapping ErrNotExist", op, name, err)
			}
		}
	}

	if err := fstest.TestFS(c, "alpha/a", "beta/dir/b", "gamma", link); err != nil {
		t.Error(err)
	}
}

func TestClientLinks(t *testing.T) {
	c, _ := treeClient(t, 0)
	for name, want := range map[string]string{
		"link":                "hello\n",
		"chain":               "hello\n",
		"dirlink/leaf.txt":    "leaf\n",
		"sub/deep/up":         "inner\n",
		"dirlink/up":          "inner\n", // ".." is relative to where the link really is
		"dirlink/../deep/up":  "",        // not a valid path at all
		"sub/deep/../deep/up": "",
	} {
		got, err := fs.ReadFile(c, name)
		if want == "" {
			if !errors.Is(err, fs.ErrInvalid) {
				t.Errorf("ReadFile(%q) error = %v, want ErrInvalid", name, err)
			}
			continue
		}
		if err != nil || string(got) != want {
			t.Errorf("ReadFile(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	for name, want := range map[string]error{
		"absolute": errOutsideModule,
		"escape":   errOutsideModule,
		"loop":     syscall.ELOOP,
		"dangling": fs.ErrNotExist,
	} {
		_, openErr := c.Open(name)
		_, statErr := c.Stat(name)
		for op, err := range map[string]error{"Open": openErr, "Stat": statErr} {
			if !errors.Is(err, want) {
				t.Errorf("%s(%q) error = %v, want %v", op, name, err, want)
			}
		}
		if info, err := c.Lstat(name); err != nil || info.Mode().Type() != fs.ModeSymlink {
			t.Errorf("Lstat(%q) = %v, %v", name, info, err)
		}
	}
	info, err := c.Stat("dirlink")
	if err != nil || !info.IsDir() || info.Name() != "dirlink" {
		t.Errorf("Stat(dirlink) = %v, %v; want a directory called dirlink", info, err)
	}
}

func TestClientErrors(t *testing.T) {
	c, dials := treeClient(t, 0)
	for _, name := range []string{"nope", "nope/deeper", "hello.txt/child", "star", "ques"} {
		if _, err := c.Open(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%q) error = %v, want ErrNotExist", name, err)
		}
		if _, err := c.ReadDir(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("ReadDir(%q) error = %v, want ErrNotExist", name, err)
		}
	}
	if _, err := c.ReadDir("hello.txt"); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("ReadDir of a file error = %v, want ENOTDIR", err)
	}
	if _, err := c.ReadLink("hello.txt"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("ReadLink of a file error = %v, want ErrInvalid", err)
	}
	before := dials.Load()
	for _, name := range []string{"", "/", "../x", "a//b", "sub/"} {
		if _, err := c.Open(name); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Open(%q) error = %v, want ErrInvalid", name, err)
		}
	}
	if dials.Load() != before {
		t.Error("invalid names reached the network")
	}

	missing := *c
	missing.Module = "nope"
	if _, err := missing.Open("."); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unknown module error = %v, want ErrNotExist", err)
	}
	for _, module := range []string{"a/b", "a\nb", "#list"} {
		bad := *c
		bad.Module = module
		if _, err := bad.Open("."); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("module %q error = %v, want ErrInvalid", module, err)
		}
	}
	if _, err := (&Client{Module: "m"}).Open("."); err == nil {
		t.Error("a Client without Dial opened something")
	}
}

func TestClientAuth(t *testing.T) {
	s, err := NewServer(&ServerModule{Name: "secure", FS: testTree(), AuthCallback: func(username, digest, challenge string) ([]byte, error) {
		if username != "tianon" {
			return nil, errors.New("unknown user")
		}
		return PasswordAuth("s3cret")(digest, challenge)
	}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	dial, _ := dialServer(t, s)
	c := &Client{Module: "secure", AuthUser: "tianon", AuthResponse: PasswordAuth("s3cret"), Dial: dial}
	if got, err := fs.ReadFile(c, "hello.txt"); err != nil || string(got) != "hello\n" {
		t.Errorf("right password: %q, %v", got, err)
	}
	c.AuthResponse = PasswordAuth("guess")
	if _, err := c.Open("hello.txt"); err == nil || !strings.Contains(err.Error(), "auth failed") {
		t.Errorf("wrong password: %v", err)
	}
	c.AuthUser, c.AuthResponse = "", nil
	if _, err := c.Open("hello.txt"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("no password: %v, want ErrPermission", err)
	}
}

// TestClientAsksForLittle checks that each operation asks only for what it needs, however much else the module holds.
func TestClientAsksForLittle(t *testing.T) {
	m := fstest.MapFS{"wanted": {Data: []byte("x")}}
	for i := range 2000 {
		m["other/"+strconv.Itoa(i)] = &fstest.MapFile{Data: []byte("y")}
	}
	s, err := NewServer(&ServerModule{Name: "m", FS: m})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	dial, dials := dialServer(t, s)
	var received atomic.Int64
	c := &Client{Module: "m", Dial: func(module string) (io.ReadWriteCloser, error) {
		conn, err := dial(module)
		return &countedConn{conn, &received}, err
	}}
	if _, err := fs.ReadFile(c, "wanted"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("reading one file took %d connections", n)
	}
	if n := received.Load(); n > 1024 {
		t.Errorf("reading one small file received %d bytes", n)
	}
}

type countedConn struct {
	io.ReadWriteCloser
	n *atomic.Int64
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestClientStreams(t *testing.T) {
	c, _ := treeClient(t, 0)
	want := testTree()["big"].Data

	t.Run("close early", func(t *testing.T) {
		f, err := c.Open("big")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := io.ReadFull(f, make([]byte, 10)); err != nil {
			t.Fatalf("Read: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := f.Read(make([]byte, 1)); !errors.Is(err, fs.ErrClosed) {
			t.Errorf("Read after Close = %v, want ErrClosed", err)
		}
	})

	t.Run("concurrently", func(t *testing.T) {
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got, err := fs.ReadFile(c, "big"); err != nil || !bytes.Equal(got, want) {
					t.Errorf("ReadFile = %d bytes, %v", len(got), err)
				}
			}()
		}
		wg.Wait()
	})

	// a transfer which goes wrong part way must never look like a complete file
	for name, tamper := range map[string]func(*tamperedConn){
		"corrupted": func(c *tamperedConn) { c.flip = 5000 },
		"cut short": func(c *tamperedConn) { c.cut = 5000 },
	} {
		for _, version := range []int{27, 33} {
			t.Run(name+" at protocol "+strconv.Itoa(version), func(t *testing.T) {
				bad := *c
				bad.Greeting.Version = version
				bad.Dial = func(module string) (io.ReadWriteCloser, error) {
					conn, err := c.Dial(module)
					tc := &tamperedConn{ReadWriteCloser: conn, flip: -1, cut: -1}
					tamper(tc)
					return tc, err
				}
				got, err := fs.ReadFile(&bad, "big")
				if err == nil || errors.Is(err, io.EOF) {
					t.Errorf("ReadFile = %d bytes, error %v; want a failure", len(got), err)
				}
			})
		}
	}
}

// tamperedConn flips one received byte, or ends the stream after some number of them (a negative position does neither).
type tamperedConn struct {
	io.ReadWriteCloser
	flip, cut, seen int
}

func (c *tamperedConn) Read(p []byte) (int, error) {
	if c.cut >= 0 {
		if c.seen >= c.cut {
			return 0, io.EOF
		}
		p = p[:min(len(p), c.cut-c.seen)]
	}
	n, err := c.ReadWriteCloser.Read(p)
	if c.flip >= c.seen && c.flip < c.seen+n {
		p[c.flip-c.seen] ^= 1
	}
	c.seen += n
	return n, err
}
