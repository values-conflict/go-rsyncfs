package rsyncfs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// sparseCounters makes a file of the given size which ends in last and holds only a counter in each 16 KiB, so that it takes none of the disk space of its length and no two of its blocks are alike (those of a file this large are about 48 KiB).
func sparseCounters(t *testing.T, dir string, size int64, last byte, mtime time.Time) {
	t.Helper()
	p := filepath.Join(dir, "big.bin")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Skipf("no room for a sparse file of %d bytes: %v", size, err)
	}
	var counter [8]byte
	for off := int64(0); off < size-1; off += 16 << 10 {
		binary.LittleEndian.PutUint64(counter[:], uint64(off))
		if _, err := f.WriteAt(counter[:], off); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.WriteAt([]byte{last}, size-1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// TestIntegration_ServerBasisPastTwoGiB checks that a client which has most of a file past 2 GiB is sent only what differs.  Its sum head then describes more than an int32 holds (blocks times their length), which only a build of rsync with a 32-bit off_t has reason to refuse, so refusing it made every update of such a file fail with the connection closed.
func TestIntegration_ServerBasisPastTwoGiB(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	peer := rsyncPeer{name: "rsync", bin: rsyncBinPaths(t)[0]}
	const size = 2<<30 + 64<<20
	src, dest := t.TempDir(), t.TempDir()
	sparseCounters(t, src, size, 1, time.Unix(2e9, 0))
	sparseCounters(t, dest, size, 2, time.Unix(1e9, 0))

	out, err := pullFromServer(t, peer, src, testAuth{}, "-rt", "--inplace", "--no-whole-file", "--stats", moduleURL("big.bin"), dest+"/")
	if err != nil {
		t.Fatalf("the client failed to update a %d byte file: %v\n%s", int64(size), err, out)
	}
	literal, matched := transferStats(t, out)
	if matched < size-size/100 || literal > size/100 {
		t.Errorf("%d bytes matched and %d sent as literal data, want nearly the whole file matched", matched, literal)
	}
	last := make([]byte, 1)
	f, err := os.Open(filepath.Join(dest, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadAt(last, size-1); err != nil || last[0] != 1 {
		t.Errorf("the last byte of the updated file is %d (%v), want 1", last[0], err)
	}
}
