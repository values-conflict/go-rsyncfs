package rsyncfuse

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// errTail is what a stream gives in place of io.EOF when the checksum which follows its data does not match.
var errTail = errors.New("checksum mismatch")

// streamFS is a filesystem of one file, which can only be read forward, in pieces no longer than chunk, as a transfer is: whatever it counts, it counts per stream.
type streamFS struct {
	data  []byte
	chunk int
	tail  error // what the stream ends with, io.EOF unless it is damaged

	opens, closes atomic.Int32
}

func (s *streamFS) Open(name string) (fs.File, error) {
	if name != "f" {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	s.opens.Add(1)
	return &stream{s: s}, nil
}

type stream struct {
	s   *streamFS
	pos int
}

func (f *stream) Stat() (fs.FileInfo, error) {
	return info{name: "f", mode: 0o644, size: int64(len(f.s.data))}, nil
}

func (f *stream) Read(p []byte) (int, error) {
	if f.pos == len(f.s.data) {
		return 0, cmpErr(f.s.tail)
	}
	n := copy(p[:min(len(p), f.s.chunk)], f.s.data[f.pos:])
	f.pos += n
	return n, nil
}

func (f *stream) Close() error {
	f.s.closes.Add(1)
	return nil
}

func cmpErr(err error) error {
	if err == nil {
		return io.EOF
	}
	return err
}

// open is a handle on the file, as the kernel gets one.
func open(t *testing.T, s *streamFS) *fileHandle {
	t.Helper()
	h, errno := newFileHandle(&mount{fsys: s}, "f")
	if errno != 0 {
		t.Fatalf("open: %v", errno)
	}
	return h
}

// readAt asks for size bytes at off, and returns what it was given.
func readAt(h *fileHandle, off int64, size int) ([]byte, syscall.Errno) {
	dest := make([]byte, size)
	res, errno := h.Read(nil, dest, off)
	if errno != 0 {
		return nil, errno
	}
	data, _ := res.Bytes(nil)
	return data, 0
}

func mustRead(t *testing.T, h *fileHandle, data []byte, off int64, size int) {
	t.Helper()
	got, errno := readAt(h, off, size)
	if errno != 0 {
		t.Fatalf("read [%d, +%d): %v", off, size, errno)
	}
	want := data[min(off, int64(len(data))):min(off+int64(size), int64(len(data)))]
	if !bytes.Equal(got, want) {
		t.Fatalf("read [%d, +%d): got %d bytes which are not the file's", off, size, len(got))
	}
}

func TestReadInOrder(t *testing.T) {
	data := bigData(bigSize)
	s := &streamFS{data: data, chunk: 32 << 10}
	h := open(t, s)
	const size = 128 << 10
	for off := 0; off < len(data); off += size {
		mustRead(t, h, data, int64(off), size)
	}
	if got := s.opens.Load(); got != 1 {
		t.Errorf("a file read from top to bottom was opened %d times, want 1", got)
	}
	if got := s.closes.Load(); got != 1 {
		t.Errorf("the finished stream was closed %d times, want 1 (it has ended, and is not kept)", got)
	}
}

// the kernel reads ahead with several requests at once, and nothing orders their arrival
func TestReadOutOfOrderWithinTheWindow(t *testing.T) {
	data := bigData(bigSize)
	s := &streamFS{data: data, chunk: 32 << 10}
	h := open(t, s)
	const size = 128 << 10
	// four at a time, each group back to front
	for group := 0; group+4*size <= len(data); group += 4 * size {
		for _, i := range []int{3, 1, 0, 2} {
			mustRead(t, h, data, int64(group+i*size), size)
		}
	}
	if got := s.opens.Load(); got != 1 {
		t.Errorf("requests which arrived out of order started the file over %d times, want 0", got-1)
	}
}

func TestReadForwardSkipsAhead(t *testing.T) {
	data := bigData(bigSize)
	s := &streamFS{data: data, chunk: 32 << 10}
	h := open(t, s)
	mustRead(t, h, data, 2<<20, 4096)
	mustRead(t, h, data, 2<<20+4096, 4096)
	if got := s.opens.Load(); got != 1 {
		t.Errorf("opened %d times, want 1", got)
	}
}

func TestReadBackPastTheWindowStartsOver(t *testing.T) {
	data := bigData(bigSize)
	s := &streamFS{data: data, chunk: 32 << 10}
	h := open(t, s)
	mustRead(t, h, data, int64(len(data))-4096, 4096) // to the very end
	mustRead(t, h, data, 0, 4096)                     // and back
	if got := s.opens.Load(); got != 2 {
		t.Errorf("opened %d times, want 2", got)
	}
	// the first stream has ended and been closed, and the second is the one in use
	if got := s.closes.Load(); got != 1 {
		t.Errorf("closed %d streams, want 1", got)
	}
	mustRead(t, h, data, 4096, 4096)
	if got := s.opens.Load(); got != 2 {
		t.Errorf("a read which follows on from the restart opened the file again (%d)", got)
	}
}

func TestReadStopsAtTheEnd(t *testing.T) {
	data := bigData(100)
	h := open(t, &streamFS{data: data, chunk: 7})
	mustRead(t, h, data, 90, 50) // a short read: the last ten bytes
	mustRead(t, h, data, 100, 50)
	mustRead(t, h, data, 5000, 50)
	mustRead(t, h, data, 0, 100) // and from before the end, again (the window holds it)
}

func TestReadEmptyFile(t *testing.T) {
	h := open(t, &streamFS{chunk: 7})
	mustRead(t, h, nil, 0, 4096)
}

// the checksum comes after the last byte, so the read which gets there has to go on to it
func TestReadChecksFileAtTheEnd(t *testing.T) {
	data := bigData(300 << 10)
	s := &streamFS{data: data, chunk: 32 << 10, tail: errTail}
	h := open(t, s)
	mustRead(t, h, data, 0, 128<<10) // not to the end, so nothing to check yet
	mustRead(t, h, data, 128<<10, 128<<10)

	// every byte of this is already in hand, and it still fails, because it is the one which could tell
	if _, errno := readAt(h, 256<<10, 44<<10); errno != syscall.EIO {
		t.Fatalf("the read which reaches the end of a damaged file = %v, want EIO", errno)
	}
	if h.f != nil || len(h.win) != 0 {
		t.Errorf("a failed stream and what came from it are still held")
	}

	// the damage is not remembered, so the part which was fine can be read again, from a new stream
	mustRead(t, h, data, 0, 4096)
	if got := s.opens.Load(); got != 2 {
		t.Errorf("opened %d times, want 2", got)
	}
}

func TestReadChecksEmptyFile(t *testing.T) {
	h := open(t, &streamFS{chunk: 7, tail: errTail})
	if _, errno := readAt(h, 0, 10); errno != syscall.EIO {
		t.Errorf("a read of an empty file whose checksum does not match = %v, want EIO", errno)
	}
}

// a file which grew since it was listed (an appended log does) is longer than its listing, and the end is still the end
func TestReadFileLongerThanListed(t *testing.T) {
	data := bigData(1000)
	s := &streamFS{data: data, chunk: 100}
	h := open(t, s)
	h.size = 900
	mustRead(t, h, data, 0, 900)
	mustRead(t, h, data, 900, 4096)
}

func TestReleaseHangsUp(t *testing.T) {
	s := &streamFS{data: bigData(1 << 20), chunk: 32 << 10}
	h := open(t, s)
	mustRead(t, h, s.data, 0, 4096)
	if errno := h.Release(nil); errno != 0 {
		t.Fatal(errno)
	}
	if got := s.closes.Load(); got != s.opens.Load() {
		t.Errorf("opened %d streams and closed %d", s.opens.Load(), got)
	}
}

func TestOpenFailures(t *testing.T) {
	m := &mount{fsys: &streamFS{}}
	if _, errno := newFileHandle(m, "missing"); errno != syscall.ENOENT {
		t.Errorf("open of a missing file = %v, want ENOENT", errno)
	}
	m = &mount{fsys: testFS()}
	if _, errno := newFileHandle(m, "dir"); errno != syscall.EISDIR {
		t.Errorf("open of a directory = %v, want EISDIR", errno)
	}
}

// the kernel may ask about one handle from many threads at once
func TestReadConcurrently(t *testing.T) {
	data := bigData(2 << 20)
	s := &streamFS{data: data, chunk: 16 << 10}
	h := open(t, s)

	const size = 64 << 10
	var offs []int64
	for off := int64(0); off < int64(len(data)); off += size {
		offs = append(offs, off)
	}
	rand.New(rand.NewPCG(3, 4)).Shuffle(len(offs), func(i, j int) { offs[i], offs[j] = offs[j], offs[i] })

	var wg sync.WaitGroup
	errs := make(chan error, len(offs))
	for _, off := range offs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, errno := readAt(h, off, size)
			if errno != 0 || !bytes.Equal(got, data[off:min(off+size, int64(len(data)))]) {
				errs <- errors.New("a concurrent read gave the wrong data")
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent reads did not finish")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// what is given to the kernel is written into its own buffer, since the window is reused
func TestReadResultIsTheCallersBuffer(t *testing.T) {
	data := bigData(1000)
	h := open(t, &streamFS{data: data, chunk: 100})
	dest := make([]byte, 10)
	res, errno := h.Read(nil, dest, 5)
	if errno != 0 {
		t.Fatal(errno)
	}
	if res.Size() != 10 || !bytes.Equal(dest, data[5:15]) {
		t.Errorf("result is not what was written into dest")
	}
}
