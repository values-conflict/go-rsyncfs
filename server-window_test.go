package rsyncfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// basisSums describes basis the way a client with blocks of blockLength bytes does.
func basisSums(basis []byte, blockLength int) (protocol.SumHead, []blockSum) {
	sh := protocol.SumHead{BLength: int32(blockLength), S2Length: 16, Remainder: int32(len(basis) % blockLength)}
	var sums []blockSum
	for off := 0; off < len(basis); off += blockLength {
		block := basis[off:min(off+blockLength, len(basis))]
		sums = append(sums, blockSum{sum1: protocol.Checksum1(block), sum2: protocol.Checksum2(block, "md5", 31, 16, 0, false), len: int32(len(block))})
	}
	sh.Count = int32(len(sums))
	return sh, sums
}

// deltaOf is what the server sends for src, read through window, to a client holding the blocks sums describes.
func deltaOf(t *testing.T, window *fileWindow, sh protocol.SumHead, sums []blockSum, inplace bool) []byte {
	t.Helper()
	var out bytes.Buffer
	st := &transferState{out: &out, ver: 31, checksum: "md5", req: &request{inplace: inplace}}
	if err := st.matchSums(window, sh, sums); err != nil {
		t.Fatalf("matchSums: %v", err)
	}
	return out.Bytes()
}

// windowOn is a window on data.
func windowOn(t *testing.T, data []byte, blockLength int32) *fileWindow {
	t.Helper()
	sum, err := protocol.NewFileHash("md5", 31, 0)
	if err != nil {
		t.Fatal(err)
	}
	return newFileWindow(bytes.NewReader(data), int64(len(data)), blockLength, sum)
}

// rebuild applies a delta to basis, in place if the client does that, and checks the whole-file checksum which ends it.
func rebuild(t *testing.T, delta, basis []byte, blockLength int, inplace bool) []byte {
	t.Helper()
	r := bytes.NewReader(delta)
	tokens := protocol.NewDeltaReader(r)
	var out []byte
	disk := bytes.Clone(basis) // what an in-place client has on disk at any moment
	for {
		literal, block, end, err := tokens.ReadToken()
		if err != nil {
			t.Fatalf("read delta: %v", err)
		}
		if end {
			break
		}
		piece := bytes.Clone(literal)
		if literal == nil {
			from := basis
			if inplace {
				from = disk
			}
			start := int(block) * blockLength
			piece = bytes.Clone(from[start:min(start+blockLength, len(basis))])
		}
		if inplace {
			if grow := len(out) + len(piece) - len(disk); grow > 0 {
				disk = append(disk, make([]byte, grow)...)
			}
			copy(disk[len(out):], piece)
		}
		out = append(out, piece...)
	}
	sum := make([]byte, 16)
	if _, err := io.ReadFull(r, sum); err != nil || r.Len() != 0 {
		t.Fatalf("read file checksum: %v, with %d bytes after it", err, r.Len())
	}
	if want := protocol.FileChecksum(out, "md5", 31, 0); !bytes.Equal(sum, want) {
		t.Errorf("file checksum = %x, want %x", sum, want)
	}
	return out
}

// edited returns a copy of basis with pieces inserted, removed, repeated, and moved about.
func edited(rng *rand.Rand, basis []byte, noise func(int) []byte) []byte {
	out := bytes.Clone(basis)
	for range rng.IntN(8) {
		at := rng.IntN(len(out) + 1)
		n := rng.IntN(1 << rng.IntN(17))
		switch rng.IntN(4) {
		case 0:
			out = append(out[:at:at], append(noise(n), out[at:]...)...)
		case 1:
			out = append(out[:at:at], out[min(at+n, len(out)):]...)
		case 2:
			piece := bytes.Clone(out[at:min(at+n, len(out))])
			to := rng.IntN(len(out) + 1)
			out = append(out[:to:to], append(piece, out[to:]...)...)
		case 3:
			clear(out[at:min(at+n, len(out))])
		}
	}
	return out
}

// TestFileWindowReadAhead checks that the delta does not depend on how little of the file is buffered.  Reading no further than asked puts every release the matcher makes to the test.
func TestFileWindowReadAhead(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 300 {
		blockLength := []int{1, 2, 7, 64, 700, 5000, 40000}[rng.IntN(7)]
		// a small alphabet makes for collisions and repeated blocks
		alphabet := []int{1, 2, 4, 256}[rng.IntN(4)]
		noise := func(n int) []byte {
			p := make([]byte, n)
			for i := range p {
				p[i] = byte(rng.IntN(alphabet))
			}
			return p
		}
		size := rng.IntN(1 << rng.IntN(19))
		if blockLength < 64 {
			size %= 5000
		}
		basis := noise(size)
		src := edited(rng, basis, noise)
		if rng.IntN(5) == 0 {
			src = noise(rng.IntN(150000))
		}
		sh, sums := basisSums(basis, blockLength)
		for _, inplace := range []bool{false, true} {
			whole := windowOn(t, src, sh.BLength)
			whole.readAhead = int64(len(src))
			want := deltaOf(t, whole, sh, sums, inplace)
			sparing := windowOn(t, src, sh.BLength)
			sparing.readAhead = 0
			got := deltaOf(t, sparing, sh, sums, inplace)
			name := strconv.Itoa(i) + " (blocks of " + strconv.Itoa(blockLength) + ", inplace " + strconv.FormatBool(inplace) + ")"
			if !bytes.Equal(got, want) {
				t.Fatalf("case %s: the delta differs when the file is read piecemeal", name)
			}
			if out := rebuild(t, got, basis, blockLength, inplace); !bytes.Equal(out, src) {
				t.Fatalf("case %s: rebuilt %d bytes, want %d", name, len(out), len(src))
			}
		}
	}
}

// TestFileWindowStaysSmall checks that only a stretch of the file around the matcher is held, however large the file.
func TestFileWindowStaysSmall(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	src := make([]byte, 16<<20)
	for i := range src {
		src[i] = byte(rng.Uint32())
	}
	const blockLength = 4096
	unrelated := make([]byte, 64*blockLength)
	for name, basis := range map[string][]byte{
		"nothing to match with": nil,
		"nothing matches":       unrelated,
		"everything matches":    src,
		"only the end matches":  src[len(src)-64*blockLength:],
	} {
		sh, sums := basisSums(basis, blockLength)
		for _, inplace := range []bool{false, true} {
			w := windowOn(t, src, sh.BLength)
			deltaOf(t, w, sh, sums, inplace)
			if limit := 2 * (minReadAhead + 4*blockLength + deltaChunkSize); cap(w.buf) > limit {
				t.Errorf("%s (inplace %v): the window grew to %d bytes, want at most %d", name, inplace, cap(w.buf), limit)
			}
		}
	}
}

// TestFileWindowStaysSmallWithLongBlocks checks the window of a client whose blocks are longer than the least read-ahead, as those of protocols before 30 can be up to 512MB: what is held follows from the block length it claims, in a fixed proportion (a block, the unsent data behind it, and the read-ahead, so three block lengths and a chunk).
func TestFileWindowStaysSmallWithLongBlocks(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	src := make([]byte, 20<<20)
	for i := range src {
		src[i] = byte(rng.Uint32())
	}
	const blockLength = 2 << 20
	for name, basis := range map[string][]byte{
		"nothing to match with": nil,
		"nothing matches":       make([]byte, 8*blockLength),
	} {
		sh, sums := basisSums(basis, blockLength)
		w := windowOn(t, src, sh.BLength)
		deltaOf(t, w, sh, sums, false)
		// the buffer grows by a quarter at a time, and its capacity is the most it ever held
		if limit := 4*blockLength + 2*(minReadAhead+deltaChunkSize); cap(w.buf) > limit {
			t.Errorf("%s: the window grew to %d bytes, want at most %d", name, cap(w.buf), limit)
		}
	}
}

// meteredFS counts the bytes read from the files of a filesystem.
type meteredFS struct {
	fs.FS
	read *atomic.Int64
}

func (m meteredFS) Open(name string) (fs.File, error) {
	f, err := m.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || info.IsDir() {
		return f, err
	}
	return meteredFile{f, m.read}, nil
}

type meteredFile struct {
	fs.File
	read *atomic.Int64
}

func (f meteredFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.read.Add(int64(n))
	return n, err
}

// TestServerReadsAsItSends checks that a client which is slow to read holds the server back, rather than having it read the whole file in.
func TestServerReadsAsItSends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := bytes.Repeat([]byte("0123456789abcdef"), 1<<18)
		var read atomic.Int64
		s, err := NewServer(&ServerModule{Name: "m", FS: meteredFS{fstest.MapFS{"big": {Data: data}}, &read}})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		dial, _ := dialServer(t, s)
		c := &Client{Module: "m", Dial: dial}
		f, err := c.Open("big")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer f.Close()
		synctest.Wait()
		if n := read.Load(); n > 2*minReadAhead {
			t.Errorf("the server read %d of %d bytes before any were asked for", n, len(data))
		}
		if got, err := io.ReadAll(f); err != nil || !bytes.Equal(got, data) {
			t.Errorf("ReadAll = %d bytes, %v", len(got), err)
		}
		if n := read.Load(); n != int64(len(data)) {
			t.Errorf("the server read %d bytes of a %d byte file", n, len(data))
		}
	})
}

// failingFS serves a file which cannot be read to the end: it stops after half of what its size promises, with err if that is set.
type failingFS struct {
	fs.FS
	name string
	err  error
}

func (s failingFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	if err != nil || name != s.name {
		return f, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var then io.Reader = strings.NewReader("")
	if s.err != nil {
		then = errorReader{s.err}
	}
	return failingFile{f, io.MultiReader(io.LimitReader(f, info.Size()/2), then)}, nil
}

type failingFile struct {
	fs.File
	r io.Reader
}

func (f failingFile) Read(p []byte) (int, error) { return f.r.Read(p) }

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// TestServerReadFailure checks that a failure to read a file whose data is already on its way spoils the checksum and is reported, and that the connection carries on.
func TestServerReadFailure(t *testing.T) {
	files := fstest.MapFS{"bad": {Data: bytes.Repeat([]byte("x"), 100000)}, "good": {Data: []byte("fine")}}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"shrinks", nil, "the file shrank"},
		{"fails", &fs.PathError{Op: "read", Path: "/secret/bad", Err: errors.New("disk on fire")}, "disk on fire"},
	} {
		for _, version := range []int{20, 27, 29, 30, 31, 33} {
			t.Run(tc.name+" at protocol "+strconv.Itoa(version), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := NewServer(&ServerModule{Name: "m", FS: failingFS{files, "bad", tc.err}})
					if err != nil {
						t.Fatalf("NewServer: %v", err)
					}
					dial, record := dialServer(t, s)
					c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial}
					if got, err := fs.ReadFile(c, "bad"); !errors.Is(err, errChecksum) {
						t.Errorf("ReadFile = %d bytes, %v; want a checksum mismatch", len(got), err)
					}
					record.results(t)

					// by hand, to read on past the bad checksum to what the server says about it
					sess, err := c.connect(query{path: "bad"})
					if err != nil {
						t.Fatalf("connect: %v", err)
					}
					defer sess.close()
					if _, _, err := sess.readList(query{path: "bad"}); err != nil {
						t.Fatalf("read file list: %v", err)
					}
					f, err := newFile(sess, &fileInfo{}, "bad")
					if err != nil {
						t.Fatalf("request: %v", err)
					}
					for {
						_, _, end, err := f.delta.ReadToken()
						if err != nil {
							t.Fatalf("read delta: %v", err)
						}
						if end {
							break
						}
					}
					if _, err := io.ReadFull(sess.in, make([]byte, f.sum.Size())); err != nil {
						t.Fatalf("read checksum: %v", err)
					}
					if err := sess.finish(); err != nil {
						t.Fatalf("finish: %v", err)
					}
					said := strings.Join(sess.mr.XferDiagnostics(), "")
					if !strings.Contains(said, `read errors mapping "bad" (in m)`) || !strings.Contains(said, tc.want) || strings.Contains(said, "secret") {
						t.Errorf("server said %q, want a read error saying %q", said, tc.want)
					}
					if version >= 30 && sess.mr.IOError()&protocol.IOERRGeneral == 0 {
						t.Error("the server did not report an I/O error")
					}
					sess.close()
					for _, err := range record.results(t) {
						if err != nil {
							t.Errorf("server: %v", err)
						}
					}
					if got, err := fs.ReadFile(c, "good"); err != nil || string(got) != "fine" {
						t.Errorf("ReadFile(good) = %q, %v", got, err)
					}
				})
			})
		}
	}
}

// TestIntegration_ServerReadFailure checks that a real client notices a file which our Server could not read all of.
func TestIntegration_ServerReadFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"bad": bytes.Repeat([]byte("x"), 100000), "good": []byte("fine")}, time.Unix(1e9, 0))
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			out, err := runClient(t, peer, []string{"-a", moduleURL(""), dest + "/"}, serveDirEnv+"="+src, serveFailEnv+"=bad")
			if exitCode(err) != 23 || !strings.Contains(out, `read errors mapping "bad"`) || strings.Contains(out, serveErrorPrefix) {
				t.Errorf("client exit %v, output:\n%s", err, out)
			}
			if got, err := os.ReadFile(filepath.Join(dest, "good")); err != nil || string(got) != "fine" {
				t.Errorf("good = %q, %v", got, err)
			}
			// rsync 2.6.0 moves a file into place before looking at whether it arrived intact, and only complains
			if peer.name == "rsync_2.6.0" {
				if !strings.Contains(out, "file corruption") {
					t.Errorf("client said nothing of the corruption:\n%s", out)
				}
			} else if got, err := os.ReadFile(filepath.Join(dest, "bad")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the client kept %d bytes of the bad file (%v)", len(got), err)
			}
		})
	}
}
