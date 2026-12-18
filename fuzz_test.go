package rsyncfs

import (
	"bytes"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// Fuzz targets for the code which meets bytes of a peer's choosing from end to end.  The oracle of each is that nothing panics or runs away, and that the Server and Client come back, since every input ends.

// fuzzFS is a small module with a bit of everything a request can be about.
func fuzzFS() fs.FS {
	return fstest.MapFS{
		"f":          {Data: []byte("some data\n")},
		"empty":      {},
		"sub/a":      {Data: []byte("a")},
		"sub/deep/b": {Data: bytes.Repeat([]byte("b"), 3000)},
		"l":          {Data: []byte("f"), Mode: fs.ModeSymlink | 0o777},
		"up":         {Data: []byte("../.."), Mode: fs.ModeSymlink | 0o777},
		"dirlink":    {Data: []byte("sub"), Mode: fs.ModeSymlink | 0o777},
	}
}

// connection is a stream of what a peer sent, which discards what is said back.
type connection struct {
	io.Reader
	io.Writer
}

func (connection) Close() error { return nil }

// FuzzHandleConnection gives the Server bytes for a client to have sent it.
func FuzzHandleConnection(f *testing.F) {
	secret := PasswordAuth("pw")
	s, err := NewServer(
		&ServerModule{Name: "mod", Comment: "a module", FS: fuzzFS()},
		&ServerModule{Name: "locked", FS: fuzzFS(), AuthCallback: func(_, digest, challenge string) ([]byte, error) { return secret(digest, challenge) }},
	)
	if err != nil {
		f.Fatal(err)
	}
	f.Add([]byte("@RSYNCD: 31.0 md5\n#list\n"))
	f.Add([]byte("@RSYNCD: 27\n\n"))
	f.Add([]byte("@RSYNCD: 31.0 md5\nlocked\nalice AAAA\n"))
	f.Add([]byte("@RSYNCD: 31.0 md5\nmod\n--server\x00--sender\x00-logDtpre.fxCv\x00.\x00mod/\x00\x00"))
	f.Add([]byte("@RSYNCD: 31.0 md5\nmod\n--server\x00--sender\x00-logDtpre.fxCv\x00.\x00mod/sub*\x00mod/up/x\x00\x00\x0amd5\x00\x00\x00\x00\x00"))
	f.Add([]byte("@RSYNCD: 27\nmod\n--server\n--sender\n-logDtpr\n.\nmod/\n\n\x00\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("@RSYNCD: 29.0\nmod\n--server\n--sender\n-vlogDtpr\n--partial\n.\nmod/sub/\n\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = s.HandleConnection(connection{bytes.NewReader(data), io.Discard})
	})
}

// recorder keeps what a daemon says to a client, to seed the fuzz target with.
type recorder struct {
	io.ReadWriteCloser
	said bytes.Buffer
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.ReadWriteCloser.Read(p)
	r.said.Write(p[:n])
	return n, err
}

// clientOps are the things the fuzz target has a Client do.
var clientOps = []func(*Client){
	func(c *Client) { _, _ = c.ReadDir(".") },
	func(c *Client) { _, _ = c.Stat("f") },
	func(c *Client) { _, _ = fs.ReadFile(c, "f") },
	func(c *Client) { _, _ = c.ReadLink("l") },
	func(c *Client) { _, _ = c.Lstat("sub") },
	func(c *Client) { _, _ = fs.ReadFile(c, "dirlink/a") },
	func(c *Client) { _, _ = c.ReadDir("sub") },
}

// FuzzClientAgainstDaemon has a Client talk to a daemon which says whatever it is given, starting from what a real one says.
func FuzzClientAgainstDaemon(f *testing.F) {
	s, err := NewServer(&ServerModule{Name: "m", Comment: "c", FS: fuzzFS()})
	if err != nil {
		f.Fatal(err)
	}
	for op := range clientOps {
		for _, version := range []int{20, 24, 27, 29, 30, 31, 33} {
			var first *recorder
			c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: func(string) (io.ReadWriteCloser, error) {
				server, client := BufPipe()
				go func() {
					defer server.Close()
					_ = s.HandleConnection(server)
				}()
				r := &recorder{ReadWriteCloser: client}
				if first == nil {
					first = r
				}
				return r, nil
			}}
			clientOps[op](c)
			if first != nil && first.said.Len() > 0 {
				f.Add(byte(op), first.said.Bytes())
			}
		}
	}
	// the module list, in root mode
	var listing *recorder
	root := &Client{Dial: func(string) (io.ReadWriteCloser, error) {
		server, client := BufPipe()
		go func() {
			defer server.Close()
			_ = s.HandleConnection(server)
		}()
		listing = &recorder{ReadWriteCloser: client}
		return listing, nil
	}}
	_, _ = root.ReadDir(".")
	if listing != nil {
		f.Add(byte(len(clientOps)), listing.said.Bytes())
	}

	f.Fuzz(func(t *testing.T, op byte, said []byte) {
		dial := func(string) (io.ReadWriteCloser, error) {
			return connection{bytes.NewReader(said), io.Discard}, nil
		}
		// the one more than there are operations is the listing of modules
		if k := int(op) % (len(clientOps) + 1); k < len(clientOps) {
			clientOps[k](&Client{Module: "m", Dial: dial})
		} else {
			_, _ = (&Client{Dial: dial}).ReadDir(".")
		}
	})
}

// FuzzWildmatch gives the matcher, and the code which reads a client's path arguments, patterns and names of a client's choosing.
func FuzzWildmatch(f *testing.F) {
	for _, seed := range []struct{ pattern, text string }{
		{"*", "name"}, {"[!a]*", "banana"}, {"[[:alpha:]]*", "x"}, {"a**b", "a/b"}, {`\*`, "*"},
		{"[a-", "a"}, {"[[:", "a"}, {"*a*a*a*a*a*a*a*a*b", strings.Repeat("a", 40)}, {"mod/sub/..", "x"},
	} {
		f.Add(seed.pattern, seed.text)
	}
	fsys := fuzzFS()
	f.Fuzz(func(t *testing.T, pattern, text string) {
		_ = wildmatch(pattern, text)
		_ = expandWildcards(fsys, pattern)
		for _, protected := range []bool{false, true} {
			for _, arg := range sourceArgs([]string{pattern, text}, "mod", protected) {
				// inside the module is relative and never climbs, whatever bytes the names are made of
				if path.IsAbs(arg.pattern) || slices.Contains(strings.Split(arg.pattern, "/"), "..") {
					t.Fatalf("sourceArgs gave %q, which is not a path inside the module", arg.pattern)
				}
			}
		}
		var r request
		r.parse(strings.Split(pattern, "\x00"))
	})
}
