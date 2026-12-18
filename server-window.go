package rsyncfs

import (
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
)

// minReadAhead is the least a [fileWindow] reads at a time (upstream MAX_MAP_SIZE).
const minReadAhead = 256 * 1024

// errShrank reports a file which ended before the length it had when it was opened.
var errShrank = errors.New("the file shrank while it was being read")

// fileWindow is a file being sent, seen through a window which only moves forward (upstream map_file and map_ptr).  Its length is fixed when it is opened: should reading fail or fall short of that, the rest reads as zeros and err says why.
type fileWindow struct {
	r         io.Reader
	size      int64
	sum       hash.Hash // of everything read, which by the end is the whole file
	readAhead int64

	buf   []byte // the file's bytes from start on
	start int64
	keep  int64 // nothing before this offset will be asked for again
	got   int64 // bytes successfully read
	err   error
}

// newFileWindow reads the file of the given size from r for a client whose blocks are of blockLength bytes.  The window holds the block being looked at, the data behind it which is not yet sent (a block and a chunk at most), and the read-ahead beyond it, so a client which claims a long block length is given memory of about three times that, however little it sent to say so, and never more than the file.  The longest it may claim is [Server.MaxBlockLength], since protocols before 30 allow 512MB.  The read-ahead cannot be much shorter than a block: each refill moves what the window still holds, which only averages out to a byte or two per byte read if a refill reads about as much as that.
func newFileWindow(r io.Reader, size int64, blockLength int32, sum hash.Hash) *fileWindow {
	return &fileWindow{r: r, size: size, sum: sum, readAhead: max(minReadAhead, int64(blockLength))}
}

// bytes returns the n bytes at offset, which must lie within the file and not before what has been released.  They are only valid until the next call.
func (w *fileWindow) bytes(offset int64, n int) []byte {
	if end := offset + int64(n); end > w.start+int64(len(w.buf)) {
		w.advance(end)
	}
	i := offset - w.start
	return w.buf[i : i+int64(n)]
}

// release records that nothing before offset is wanted any more.
func (w *fileWindow) release(offset int64) { w.keep = max(w.keep, offset) }

// advance reads on until the window reaches end, first making room by dropping what has been released.
func (w *fileWindow) advance(end int64) {
	if drop := min(w.keep-w.start, int64(len(w.buf))); drop > 0 {
		w.buf = w.buf[:copy(w.buf, w.buf[drop:])]
		w.start += drop
	}
	// a jump past everything read still reads (and hashes) what lies between
	have := len(w.buf)
	want := int(min(end+w.readAhead, w.size) - w.start)
	w.buf = slices.Grow(w.buf, want-have)[:want]
	w.fill(w.buf[have:])
}

// fill reads the next len(p) bytes of the file.
func (w *fileWindow) fill(p []byte) {
	n := 0
	if w.err == nil {
		var err error
		n, err = io.ReadFull(w.r, p)
		w.got += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = errShrank
			}
			w.err = fmt.Errorf("after %d of %d bytes: %w", w.got, w.size, err)
		}
	}
	clear(p[n:])
	w.sum.Write(p)
}

// checksum reads whatever remains and returns the whole-file checksum.  After a failure to read, it is deliberately one which cannot match: all zeros, unless that is what the data happens to sum to (upstream match_sums).
func (w *fileWindow) checksum() []byte {
	for w.start+int64(len(w.buf)) < w.size {
		w.release(w.start + int64(len(w.buf)))
		w.advance(w.start + int64(len(w.buf)) + 1)
	}
	sum := w.sum.Sum(nil)
	if w.err == nil {
		return sum
	}
	bad := make([]byte, len(sum))
	if !slices.ContainsFunc(sum, func(b byte) bool { return b != 0 }) {
		bad[len(bad)-1] = 1
	}
	return bad
}
