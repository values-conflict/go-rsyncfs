package rsyncfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// Tests of the limits which keep a daemon from choosing how much memory or time a [Client] gives it.

// lyingFS lists a file as small and then opens one which is another size: the file grew, or the daemon is not telling the truth.
type lyingFS struct {
	fs.FS
	name string
	open int // the length of the file which Open returns
}

// Stat is truthful, which is what the listing is made from.
func (l lyingFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(l.FS, name) }

func (l lyingFS) Open(name string) (fs.File, error) {
	if name != l.name {
		return l.FS.Open(name)
	}
	return &lyingFile{Reader: bytes.NewReader(bytes.Repeat([]byte("x"), l.open)), info: fstest.MapFS{name: {Data: make([]byte, l.open), Mode: 0o644}}}, nil
}

type lyingFile struct {
	*bytes.Reader
	info fs.FS
}

func (f *lyingFile) Stat() (fs.FileInfo, error) { return fs.Stat(f.info, "f") }
func (f *lyingFile) Close() error               { return nil }

// TestClientBoundsFileData checks that a file may grow between being listed and being read, but that a daemon cannot make a caller who reads to the end take whatever it likes.
func TestClientBoundsFileData(t *testing.T) {
	for _, tt := range []struct {
		name    string
		listed  int
		sent    int
		wantErr string // empty: the whole file
	}{
		{"as listed", 10, 10, ""},
		{"shorter than listed", 10, 3, ""},
		{"grown a little", 10, 700, ""},
		{"grown by as much as is allowed", 100, int(100 + maxGrowth(100)), ""},
		{"grown past what is allowed", 10, 3 << 20, "far more data"},
		{"an empty file which is not", 0, 2 << 20, "far more data"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := fstest.MapFS{"f": {Data: make([]byte, tt.listed), Mode: 0o644}}
				s, err := NewServer(&ServerModule{Name: "m", FS: lyingFS{FS: base, name: "f", open: tt.sent}})
				if err != nil {
					t.Fatal(err)
				}
				dial, _ := dialServer(t, s)
				c := &Client{Module: "m", Dial: dial}
				got, err := fs.ReadFile(c, "f")
				if tt.wantErr == "" {
					if err != nil || len(got) != tt.sent {
						t.Fatalf("ReadFile = %d bytes, %v; want %d bytes", len(got), err, tt.sent)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !errors.Is(err, errExcessData) {
					t.Fatalf("ReadFile = %d bytes, %v; want an error about %q", len(got), err, tt.wantErr)
				}
				if len(got) > int(maxGrowth(int64(tt.listed))+int64(tt.listed))+deltaChunkSize {
					t.Errorf("took %d bytes of a file listed with %d before it stopped", len(got), tt.listed)
				}
			})
		})
	}
}

// flistOf is a file list for protocol 31 holding the named files, as a daemon sends it.
func flistOf(t *testing.T, names ...string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := protocol.NewFlistWriter(&buf, 31, true)
	for _, name := range names {
		if err := w.WriteEntry(&protocol.FlistEntry{Name: name, Mode: 0o100644, Size: 1, Mtime: 1e9}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.WriteEndMarker(0); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteIDLists(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// TestClientBoundsFileLists checks that a daemon cannot make a listing take more memory than the budget, however it sends its entries.
func TestClientBoundsFileLists(t *testing.T) {
	t.Parallel()
	names := make([]string, 200)
	for i := range names {
		names[i] = fmt.Sprintf("file-%03d", i)
	}
	long := strings.Repeat("n", 3000)
	// what the budget charges for names
	need := func(names ...string) int64 {
		var total int64
		for _, name := range names {
			total += entryOverhead + int64(len(name))
		}
		return total
	}
	for _, tt := range []struct {
		name    string
		names   []string
		budget  int64
		wantErr error
	}{
		{"within the budget", names, need(names...), nil},
		{"unset", names, 0, nil},
		{"negative", names, -1, nil},
		{"one byte over", names, need(names...) - 1, errListTooLarge},
		{"a few very long names", []string{long, long + "1", long + "2"}, need(long, long+"1", long+"2") - 1, errListTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &session{version: 31, varintFlist: true, in: flistOf(t, tt.names...), mr: mux.NewReader(bytes.NewReader(nil)), maxList: tt.budget}
			entries, _, err := s.readList(query{path: ".", contents: true})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("readList error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && len(entries) != len(tt.names) {
				t.Errorf("readList returned %d entries, want %d", len(entries), len(tt.names))
			}
		})
	}
}

// TestClientMaxListMemory checks that how much a file list may take is the Client's to say, through the whole of a request, and that the error says what to change.
func TestClientMaxListMemory(t *testing.T) {
	m := fstest.MapFS{}
	for i := range 100 {
		m[fmt.Sprintf("d/file-%03d", i)] = &fstest.MapFile{Data: []byte("x"), Mode: 0o644}
	}
	for _, tt := range []struct {
		name  string
		limit int64
		ok    bool
	}{
		{"unset", 0, true},
		{"room for it all", 1 << 20, true},
		{"room for far too few", 5 * entryOverhead, false},
		{"no limit to speak of", math.MaxInt64, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := NewServer(&ServerModule{Name: "m", FS: m})
				if err != nil {
					t.Fatal(err)
				}
				dial, _ := dialServer(t, s)
				c := &Client{Module: "m", Dial: dial, MaxListMemory: tt.limit}
				entries, err := c.ReadDir("d")
				if tt.ok {
					if err != nil || len(entries) != 100 {
						t.Fatalf("ReadDir = %d entries, %v; want 100 entries", len(entries), err)
					}
					return
				}
				if !errors.Is(err, errListTooLarge) || !strings.Contains(err.Error(), "MaxListMemory") {
					t.Fatalf("ReadDir = %d entries, %v; want an error naming Client.MaxListMemory", len(entries), err)
				}
			})
		})
	}
}

// askingConn is a daemon which does nothing but ask for authentication: what it is sent is of no interest to it.
type askingConn struct{ io.Reader }

func (a askingConn) Write(p []byte) (int, error) { return len(p), nil }
func (a askingConn) Close() error                { return nil }

// TestClientGivesUpOnEndlessChallenges checks that a daemon which asks for authentication again and again is not answered for ever, since each answer tells it what the password hashes to for a challenge it chose.
func TestClientGivesUpOnEndlessChallenges(t *testing.T) {
	t.Parallel()
	daemon := askingConn{strings.NewReader(strings.Repeat("@RSYNCD: AUTHREQD abcdef\n", 100))}
	responded := 0
	c := &Client{Module: "m", AuthUser: "u", AuthResponse: func(string, string) ([]byte, error) {
		responded++
		return []byte("x"), nil
	}}
	err := c.handshake(&session{conn: daemon, out: daemon, ndx: &protocol.NdxState{}, recvNdx: &protocol.NdxState{}, version: 31}, query{path: ".", contents: true})
	if err == nil || !strings.Contains(err.Error(), "repeatedly") {
		t.Fatalf("handshake error = %v, want a refusal to keep answering", err)
	}
	if responded != maxAuthRounds {
		t.Errorf("answered %d challenges, want %d", responded, maxAuthRounds)
	}
}
