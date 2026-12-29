package rsyncfs

// Port of the upstream testsuite test protocol/checksum-duplicate-chains.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: duplicate-chain handling in hash_search() (match.c, https://github.com/RsyncProject/rsync/issues/1115).  When one weak checksum covers thousands of *identical* basis blocks, every offset that weak-collides would otherwise re-walk the whole duplicate run (bounded only by MAX_CHAIN_LEN, so a valid block buried behind more than 1024 duplicates would never be found and its data would go out literal).  The 3.5.2 fix unlinks, during the walk, any candidate whose strong digest is identical to the one that just failed (last_false_sum2): the duplicates fall out of the chain on the first collision and the buried valid blocks become reachable with bounded false alarms.
//
// Our implementation: the Server's hashSearch (server-match.go) is the ported hash_search and carries the same unlink, along with the pinning of blocks which an --inplace client has at the same offset in both files.
//
// Oracle: (1) case 1 (forward layout): the source's leading blocks sit behind 1500 duplicate colliding blocks in the generator's chain -- without the unlink the per-offset cap hides them and their data goes out literal; with it every block of the 1508-block payload is matched (zero literal) and the stream reconstructs the payload byte-for-byte; (2) case 2 (multi-group interleaved): four colliding block types (A, B, D, E) are stacked 600-deep in two of the groups -- again every one of the source's 16 blocks must be matched with zero literal.  (3) the --inplace cases leave literal exactly the data which no usable block holds.  Every transfer runs under the shared 10-second read deadline (an unbounded walk of a 1508-entry chain at every offset of a megabyte file is a hang, not a slow test).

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

const dupChainBlock = 704

// dupBlock is a fill block with the (+1,-2,+1) perturbation at offset p:
// the deltas cancel in both halves of the rolling checksum, so every perturbation offset shares the plain fill's weak checksum while the strong digest differs per offset.
func dupBlock(p int, fill byte) []byte {
	b := make([]byte, dupChainBlock)
	for i := range b {
		b[i] = fill
	}
	b[p]++
	b[p+1] -= 2
	b[p+2]++
	return b
}

// runDupChainTransfer drives one hand-written proto-27 generator at the Server: the standard handshake, then a transfer selector for "f" whose sum table is blocks (the generator's basis).  It returns the source implied by the delta stream, the whole-file checksum the Server sent, the negotiated seed, and the match/literal byte counts.
func runDupChainTransfer(t *testing.T, src, blocks []byte, options ...string) ([]byte, []byte, int32, int, int) {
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

	// a stalled matcher means a stalled stream: the read deadline is the watchdog (an unbounded chain walk over a megabyte file hangs)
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

	// the transfer: a selector for "f" (ndx 1), the sum head, then the per-block sums of the generator's basis
	count := len(blocks) / dupChainBlock
	mustWrite(bint32(1))
	mustWrite(append(append(append(bint32(int32(count)), bint32(dupChainBlock)...), bint32(16)...), bint32(0)...))
	for off := 0; off < len(blocks); off += dupChainBlock {
		b := blocks[off : off+dupChainBlock]
		mustWrite(append(bint32(int32(protocol.Checksum1(b))), protocol.Checksum2(b, "md4", 27, 16, seed, false)...))
	}

	// the Server echoes the selector and sum head, then streams the delta: int32(>0) + literal data, int32(<0) + nothing (a match reference to basis block -(n+1)), int32(0) to end, then the whole-file checksum
	echoNdx := binary.LittleEndian.Uint32(mustRead(mr, 4))
	if int32(echoNdx) != 1 {
		t.Fatalf("echoed selector = %d, want 1", echoNdx)
	}
	mustRead(mr, 16) // echoed sum head
	var rebuilt []byte
	matchBytes, litBytes := 0, 0
	for {
		n := int32(binary.LittleEndian.Uint32(mustRead(mr, 4)))
		if n == 0 {
			break
		}
		if n > 0 {
			litBytes += int(n)
			rebuilt = append(rebuilt, mustRead(mr, int(n))...)
		} else {
			idx := int(-(n + 1))
			if idx >= count {
				t.Fatalf("match reference %d out of range (basis has %d blocks)", idx, count)
			}
			rebuilt = append(rebuilt, blocks[idx*dupChainBlock:(idx+1)*dupChainBlock]...)
			matchBytes += dupChainBlock
		}
	}
	fileSum := mustRead(mr, 16)

	// tear down: NDX_DONE ends the selector loop at proto 27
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
	return rebuilt, fileSum, seed, matchBytes, litBytes
}

func TestUpstream_ChecksumDuplicateChains(t *testing.T) {
	// block types: four perturbation offsets all share the fill's weak checksum but have distinct strong digests
	a, b := dupBlock(0, 100), dupBlock(4, 100)
	if got, want := protocol.Checksum1(a), protocol.Checksum1(b); got != want {
		t.Fatalf("perturbation changed the weak checksum: %x vs %x", got, want)
	}

	// case 1 (forward layout): the source's 8 leading A blocks sit behind 1500 duplicate B blocks in the generator's chain; the unlink must drain the duplicate run so the A blocks stay reachable; without it the per-offset cap buries them and their 5632 bytes go out literal
	var payload1 []byte
	for i := 0; i < 8; i++ {
		payload1 = append(payload1, a...)
	}
	for i := 0; i < 1500; i++ {
		payload1 = append(payload1, b...)
	}
	rebuilt, fileSum, seed, matchBytes, litBytes := runDupChainTransfer(t, payload1, payload1)
	if !bytes.Equal(rebuilt, payload1) {
		t.Fatalf("case 1: reconstructed %d bytes, want %d (payload)", len(rebuilt), len(payload1))
	}
	if matchBytes != len(payload1) || litBytes != 0 {
		t.Errorf("case 1: matched %d bytes / %d literal, want all %d matched (buried blocks not reachable)", matchBytes, litBytes, len(payload1))
	}
	if want := protocol.FileChecksum(payload1, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("case 1: whole-file checksum = %x, want %x", fileSum, want)
	}

	// case 2 (multi-group interleaved): the generator's chain stacks four colliding groups -- 4 x A, 600 x B, 4 x D, 600 x E (1208 entries, past the per-offset cap) -- and the source asks for A, then D, then B, then E.  Each group's leader must survive the duplicate runs behind it and be matched
	d, e := dupBlock(8, 100), dupBlock(12, 100)
	var basis2, src2 []byte
	for i := 0; i < 4; i++ {
		basis2 = append(basis2, a...)
	}
	for i := 0; i < 600; i++ {
		basis2 = append(basis2, b...)
	}
	for i := 0; i < 4; i++ {
		basis2 = append(basis2, d...)
	}
	for i := 0; i < 600; i++ {
		basis2 = append(basis2, e...)
	}
	for _, blk := range [][]byte{a, d, b, e, a, d, b, e, a, d, b, e, a, d, b, e} {
		src2 = append(src2, blk...)
	}
	rebuilt, fileSum, seed, matchBytes, litBytes = runDupChainTransfer(t, src2, basis2)
	if !bytes.Equal(rebuilt, src2) {
		t.Fatalf("case 2: reconstructed %d bytes, want %d (source)", len(rebuilt), len(src2))
	}
	if matchBytes != len(src2) || litBytes != 0 {
		t.Errorf("case 2: matched %d bytes / %d literal, want all %d matched (group leaders buried behind duplicate runs)", matchBytes, litBytes, len(src2))
	}
	if want := protocol.FileChecksum(src2, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("case 2: whole-file checksum = %x, want %x", fileSum, want)
	}
}

// TestUpstream_ChecksumDuplicateChainsInPlace covers the two --inplace cases: a block which sits at the same offset in both files is pinned there (SUMFLG_SAME_OFFSET) and stays reachable, and its surplus duplicates are unlinked.
func TestUpstream_ChecksumDuplicateChainsInPlace(t *testing.T) {
	a, b, d := dupBlock(0, 100), dupBlock(4, 100), dupBlock(8, 100)
	x, y := bytes.Repeat([]byte{88}, dupChainBlock), bytes.Repeat([]byte{69}, dupChainBlock)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	times := func(block []byte, n int) []byte { return bytes.Repeat(block, n) }

	for _, tt := range []struct {
		name       string
		basis, src []byte
		literal    int
	}{
		{
			// block 0 is matched in place and pinned; block 2, also an A, expires once the output passes it and must not have displaced block 0 from the chain
			name:    "pinned block preserved",
			basis:   join(a, y, a, times(y, 20), times(b, 1200)),
			src:     join(a, d, x, times(a, 20)),
			literal: 2 * dupChainBlock,
		},
		{
			// 1500 identical blocks are all pinned; all but one must be unlinked so that the A at block 0 behind them stays within reach
			name:    "pinned duplicates unlinked",
			basis:   join(a, times(b, 1500), a),
			src:     join(a, times(b, 1500), x, times(a, 16)),
			literal: dupChainBlock,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rebuilt, fileSum, seed, matched, literal := runDupChainTransfer(t, tt.src, tt.basis, "--inplace")
			if !bytes.Equal(rebuilt, tt.src) {
				t.Fatalf("reconstructed %d bytes, want %d", len(rebuilt), len(tt.src))
			}
			if literal != tt.literal || matched != len(tt.src)-tt.literal {
				t.Errorf("matched %d bytes / %d literal, want %d / %d", matched, literal, len(tt.src)-tt.literal, tt.literal)
			}
			if want := protocol.FileChecksum(tt.src, "md4", 27, seed); !bytes.Equal(fileSum, want) {
				t.Fatalf("whole-file checksum = %x, want %x", fileSum, want)
			}
		})
	}
}
