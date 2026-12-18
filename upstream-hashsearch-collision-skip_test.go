package rsyncfs

// Port of the upstream testsuite test hashsearch-collision-skip_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: hash_search() (match.c) spent O(chain length) work at every file offset whenever a rolling checksum collided with many basis blocks -- trivially many for a malicious generator, and naturally many in disk/VM images with long runs of identical blocks.  A 40000-block basis sharing one weak checksum took ~18.4s to sync 60KB before the 3.5.2 bounds, and the cost grows with the square of the file size (https://github.com/RsyncProject/rsync/issues/217, CVE-2026-119741).  Upstream now caps the per-offset chain scan (MAX_CHAIN_LEN) and skips the rest of the window after consecutive weak collisions, keeping collision runs O(file size / block length) without losing any match at the skip boundaries.
//
// Our implementation: the Server's hashSearch (server-match.go) is the ported hash_search, and the port carries both bounds.  The attack shape is kept: a hand-written proto-27 generator offers 40000 basis blocks that all share the source's weak checksum -- a (+1,-2,+1) byte perturbation preserves the rolling sum while changing the strong digest -- and no block strong-matches the source, so every offset weak-collides against the full 40000-entry chain.
//
// Oracle: (1) the delta stream is produced under a 10-second read deadline -- before the bounds the same transfer walks a 40000-entry chain at every offset of the source and takes minutes, so a stall is a hang, not a slow test; (2) the stream reconstructs the source byte-for-byte (everything literal -- capped candidates are skipped, never corrupted); (3) a positive control whose basis blocks do match confirms the cap and the skip do not suppress real matches.

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

const (
	collisionBlockLen = 704
	collisionFill     = byte(0x64)
	collisionBlocks   = 40000
)

// collisionSource is the file the daemon serves: ten full fill blocks plus an unaligned tail, like the upstream test's long-flood case.
func collisionSource() []byte {
	return bytes.Repeat([]byte{collisionFill}, 10*collisionBlockLen+137)
}

// makeCollisionBlock is a fill block with the (+1,-2,+1) perturbation at offset p: the deltas cancel in both halves of the rolling checksum, so the weak sum is unchanged while the strong digest differs from the plain fill.
func makeCollisionBlock(p int) []byte {
	b := make([]byte, collisionBlockLen)
	for i := range b {
		b[i] = collisionFill
	}
	b[p]++
	b[p+1] -= 2
	b[p+2]++
	return b
}

// runHashsearchCollisionTransfer drives one hand-written proto-27 generator at the Server: the standard handshake, then a transfer selector for "f" whose sum table is the crafted basis -- blocks that strong-match the source when matchBasis is true, weak-collision-only when false.  It returns the source implied by the delta stream, the whole-file checksum the Server sent, the negotiated seed, and the match-token count.
func runHashsearchCollisionTransfer(t *testing.T, src []byte, matchBasis bool, count int, options ...string) ([]byte, []byte, int32, int) {
	t.Helper()

	mod := &ServerModule{
		Name: "mod",
		FS: fstest.MapFS{
			"f": &fstest.MapFile{Data: src, Mode: 0o644},
		},
	}
	s, err := NewServer(mod)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	serverConn, clientConn := net.Pipe()
	done := serve(t, s, serverConn, clientConn)

	// a stalled matcher means a stalled stream: the read deadline is the watchdog (the pre-bounds transfer takes minutes on this basis)
	deadline := time.Now().Add(10 * time.Second * raceSlowdown)
	mustRead := func(r io.Reader, n int) []byte {
		t.Helper()
		if err := clientConn.SetReadDeadline(deadline); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatalf("read %d bytes: %v", n, err)
		}
		return buf
	}
	mustWrite := func(b []byte) {
		t.Helper()
		if err := clientConn.SetWriteDeadline(deadline); err != nil {
			t.Fatalf("set write deadline: %v", err)
		}
		if _, err := clientConn.Write(b); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	readTextLine := func() string {
		t.Helper()
		var buf []byte
		for {
			b := mustRead(clientConn, 1)
			if b[0] == '\n' {
				break
			}
			buf = append(buf, b[0])
		}
		return string(buf)
	}
	bint32 := func(v int32) []byte {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(v))
		return b[:]
	}

	// handshake: proto 27, no auth, newline-terminated args, no compat flags or algorithm negotiation, raw seed
	if g := readTextLine(); !strings.HasPrefix(g, "@RSYNCD: ") {
		t.Fatalf("server greeting = %q", g)
	}
	mustWrite([]byte("@RSYNCD: 27\n"))
	mustWrite([]byte("mod\n"))
	if l := readTextLine(); l != "@RSYNCD: OK" {
		t.Fatalf("auth response = %q", l)
	}
	mustWrite([]byte(strings.Join(slices.Concat([]string{"--server", "--sender", "-vlogDtpre"}, options, []string{".", "mod/"}), "\n") + "\n\n"))
	seed := int32(binary.LittleEndian.Uint32(mustRead(clientConn, 4)))
	// legacy exclude list: a single zero length
	mustWrite([]byte{0, 0, 0, 0})

	// the seed is the last raw write: everything the Server sends from the file list on is multiplexed (proto >= 23), so read it through a mux reader, which transparently reassembles MSG_DATA frames
	mr := mux.NewReader(clientConn)
	if _, err := mr.ReadDataChunk(); err != nil { // the flist
		t.Fatalf("read flist frame: %v", err)
	}

	// craft the basis: every block weak-collides with the plain fill windows; when matchBasis the blocks are the plain fill itself
	plain := make([]byte, collisionBlockLen)
	for i := range plain {
		plain[i] = collisionFill
	}
	wantWeak := protocol.Checksum1(plain)
	blocks := make([][]byte, count)
	for i := range blocks {
		if matchBasis {
			blocks[i] = plain
			continue
		}
		blocks[i] = makeCollisionBlock(i % (collisionBlockLen - 2))
		if got := protocol.Checksum1(blocks[i]); got != wantWeak {
			t.Fatalf("perturbation at %d changed the weak checksum: %x, want %x", i%(collisionBlockLen-2), got, wantWeak)
		}
	}

	// the attack: a transfer selector for "f" (ndx 1), the sum head, then the 40000-entry sum table
	mustWrite(bint32(1))
	mustWrite(append(append(append(bint32(int32(count)), bint32(collisionBlockLen)...), bint32(16)...), bint32(0)...))
	for _, b := range blocks {
		mustWrite(append(bint32(int32(protocol.Checksum1(b))), protocol.Checksum2(b, "md4", 27, 16, seed, false)...))
	}

	// the Server echoes the selector and sum head, then streams the delta: int32(>0) + literal data, int32(<0) + nothing (a match reference to basis block -(n+1)), int32(0) to end, then the whole-file checksum
	echoNdx := binary.LittleEndian.Uint32(mustRead(mr, 4))
	if int32(echoNdx) != 1 {
		t.Fatalf("echoed selector = %d, want 1", echoNdx)
	}
	mustRead(mr, 16) // echoed sum head
	var rebuilt []byte
	matchCount := 0
	for {
		n := int32(binary.LittleEndian.Uint32(mustRead(mr, 4)))
		if n == 0 {
			break
		}
		if n > 0 {
			rebuilt = append(rebuilt, mustRead(mr, int(n))...)
		} else {
			idx := int(-(n + 1))
			if idx >= len(blocks) {
				t.Fatalf("match reference %d out of range", idx)
			}
			rebuilt = append(rebuilt, blocks[idx]...)
			matchCount++
		}
	}
	fileSum := mustRead(mr, 16)

	// tear down: NDX_DONE ends the selector loop at proto 27; the rest of the session (stats, goodbye) is not under test
	mustWrite(bint32(-1))
	clientConn.Close()
	select {
	case err := <-done:
		if err != nil && !hungUp(err) {
			t.Errorf("server: %v", err)
		}
	case <-time.After(5 * time.Second * raceSlowdown):
		t.Fatal("server goroutine did not exit after the client closed")
	}
	return rebuilt, fileSum, seed, matchCount
}

func TestUpstream_HashsearchCollisionSkip(t *testing.T) {
	src := collisionSource()

	// the collision flood: 40000 weak-identical, strong-distinct basis blocks against a source of plain fill; no block strong-matches, so the delta is the whole source as literals -- and producing it must stay fast, not walk a 40000-entry chain at every offset
	rebuilt, fileSum, seed, matchCount := runHashsearchCollisionTransfer(t, src, false, collisionBlocks)
	if !bytes.Equal(rebuilt, src) {
		t.Fatalf("collision-flood delta reconstructed %d bytes, want %d (source)", len(rebuilt), len(src))
	}
	if matchCount != 0 {
		t.Errorf("collision flood emitted %d match tokens, want 0 (no block strong-matches)", matchCount)
	}
	if want := protocol.FileChecksum(src, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("whole-file checksum = %x, want %x", fileSum, want)
	}
}

func TestUpstream_HashsearchCollisionSkip_MatchesStillFound(t *testing.T) {
	src := collisionSource()

	// positive control: the same shape of basis, but the blocks are the plain fill, so every full window strong-matches; the cap and the collision skip must not suppress those matches
	rebuilt, fileSum, seed, matchCount := runHashsearchCollisionTransfer(t, src, true, collisionBlocks)
	if !bytes.Equal(rebuilt, src) {
		t.Fatalf("matching-basis delta reconstructed %d bytes, want %d (source)", len(rebuilt), len(src))
	}
	// the first 10 full windows match; the 137-byte tail is literal
	if matchCount != 10 {
		t.Errorf("matching basis emitted %d match tokens, want 10 (the full windows)", matchCount)
	}
	if want := protocol.FileChecksum(src, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("whole-file checksum = %x, want %x", fileSum, want)
	}
}
