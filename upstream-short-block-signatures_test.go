package rsyncfs

// Port of the upstream testsuite test transfer/short-block-signatures.py (upstream rsync @ d22a46ce, "Release 3.5.3"), with the wire half of transfer/rolling-checksum-blocks.py.
// https://github.com/RsyncProject/rsync/pull/1232
// https://github.com/RsyncProject/rsync/pull/1233
//
// What the upstream test catches (short-block-signatures): the sender must hold the strong sum of each block of the receiver's file at the width at which the receiver sent it, which is not the width of the digest.  Below protocol 27 the width is not on the wire at all (2 bytes the first time a file is sent), and from there on a receiver sends as few bytes as the size of the file allows, which for a file of a few blocks is 2.  A sender which spaced the sums out at the length of the digest read each of them from the wrong place, and the test makes that show: it sends 32 blocks of 700 bytes, `@` all through them but for `A>A` at a different place in each, so that every one has the weak sum of every other, and the source is those blocks in the opposite order, so that each of them can only be found by its strong sum.  The delta must match all 32 (22400 bytes matched, and none literal) and rebuild the source, at protocols 26 and 31.
//
// What the upstream test catches (rolling-checksum-blocks): the weak sum which the sender rolls from one offset to the next must be the one which a fresh sum of the same bytes gives, since it is the receiver's fresh sums of its blocks which the rolled one is looked up in.  Upstream added an AArch64 implementation of the fresh sum (NEON), which is C and has no counterpart here, so what is pinned is the rule which holds for any implementation: for block sizes of 15, 16, 17, 63, 64, 65, 700, and 4096, a source of one byte followed by a file of four blocks and a short fifth one is matched block for block, every byte of the file but that one.  The window must slide across the extra byte before it finds the first block (a rolled sum at work), and the short block at the end is a fresh sum of the bytes which remain.  A second source for each block size has the extra byte just before the short block, so that the window is also rolled as it shrinks at the end of the file.
//
// Our implementation: the Server cuts each block's strong sum from the sum table at the width of the sum head (`receiveSums` in `server-match.go`), and compares at the width it holds (`matches`), so that the two agree wherever the sums came from.  The weak sum rolls in `rolling.roll`, which also handles a window which shrinks at the end of the file, and a block's weak sum is a fresh [protocol.Checksum1].
//
// Oracle: a hand-written generator drives the Server over the real handshake (a [Client] sends the request, with `--checksum-seed=42` added so that the strong sums are the same on every run), asks for the file with the block sums of its basis, and reads the delta.  The tokens must name the blocks which hold the data, in order (31 down to 0 for the permuted blocks), nothing is literal but the one byte which the source has and the basis has not, and the file which the tokens and literals make is the source.  The 32 strong sums of the first test are checked to be pairwise distinct at the width sent, so that a collision of 2 bytes could not decide the result.  The test runs in a bubble, where a stalled conversation fails at once.

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// shortSumSeed is the checksum seed which the generators of this file ask for, so that the strong sums are the same on every run.
const shortSumSeed = 42

// seededConn is the connection of a [Client] whose request also names a checksum seed, which the Client never sends itself.
type seededConn struct {
	io.ReadWriteCloser
	delimiter string // what ends an argument
}

// Write adds the option after the "--sender" argument, which the Client writes on its own (as it does each argument).
func (c seededConn) Write(p []byte) (int, error) {
	if string(p) != "--sender" {
		return c.ReadWriteCloser.Write(p)
	}
	added := []byte("--sender" + c.delimiter + fmt.Sprintf("--checksum-seed=%d", shortSumSeed))
	if _, err := c.ReadWriteCloser.Write(added); err != nil {
		return 0, err
	}
	return len(p), nil
}

// startSeededPull is [startLegacyPull] for any protocol, with the seed of [shortSumSeed], and is as much for use inside a [synctest] bubble.
func startSeededPull(t *testing.T, version int, files fs.FS) *legacyPull {
	t.Helper()
	s, err := NewServer(&ServerModule{Name: testModule, FS: files})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server, client := BufPipe()
	done := serve(t, s, server, client)

	delimiter := "\n"
	if version >= 30 {
		delimiter = "\x00"
	}
	c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: version}, Dial: dialOnce(seededConn{client, delimiter})}
	root := query{path: ".", contents: true}
	sess, err := c.connect(root)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if sess.seed != shortSumSeed {
		t.Fatalf("checksum seed = %d, want the %d which was asked for", sess.seed, shortSumSeed)
	}
	if _, _, err := sess.readList(root); err != nil {
		t.Fatalf("read file list: %v", err)
	}
	return &legacyPull{conn: client, version: version, sess: sess, in: &flushedMux{sess.in}, done: done}
}

// strongSum is the strong sum of a block, cut to width bytes, as the Server computes it.
func (p *legacyPull) strongSum(block []byte, width int) []byte {
	return protocol.Checksum2(block, p.sess.checksum, p.version, width, p.sess.seed, p.sess.compatFlags&protocol.CompatChksumSeedFix != 0)
}

// shortSumDelta is the delta which a Server answers a request for a file with.
type shortSumDelta struct {
	rebuilt []byte  // the file which the delta makes from the basis
	blocks  []int32 // the blocks of the basis which the match tokens name, in order
	literal int     // bytes of literal data
}

// matched is the number of bytes of the basis which the delta reuses.
func (d shortSumDelta) matched(basis []byte, blockLength int) int {
	n := 0
	for _, b := range d.blocks {
		n += min(blockLength, len(basis)-int(b)*blockLength)
	}
	return n
}

// pullDelta asks for the file at ndx 1 (the one the module has) with the sums of the blocks of basis, each at width bytes, and reads the delta and the file's checksum, which it checks, and then the end of the conversation.  Below protocol 27 the width is not sent.
func (p *legacyPull) pullDelta(t *testing.T, basis []byte, blockLength, width int) shortSumDelta {
	t.Helper()
	out := p.sess.out
	if err := protocol.WriteSelector(out, p.sess.ndx, p.version, &protocol.Selector{Ndx: 1, Iflags: protocol.ItemTransfer}); err != nil {
		t.Fatalf("write selector: %v", err)
	}
	head := protocol.SumHead{Count: int32((len(basis) + blockLength - 1) / blockLength), BLength: int32(blockLength), S2Length: int32(width), Remainder: int32(len(basis) % blockLength)}
	if err := protocol.WriteSumHead(out, head, p.version); err != nil {
		t.Fatalf("write sum head: %v", err)
	}
	for off := 0; off < len(basis); off += blockLength {
		block := basis[off:min(off+blockLength, len(basis))]
		if err := protocol.WriteInt32(out, int32(protocol.Checksum1(block))); err != nil {
			t.Fatalf("write weak sum: %v", err)
		}
		if _, err := out.Write(p.strongSum(block, width)); err != nil {
			t.Fatalf("write strong sum: %v", err)
		}
	}

	if sel, err := protocol.ReadSelector(p.in, p.sess.recvNdx, p.version); err != nil || sel.Ndx != 1 {
		t.Fatalf("echoed selector = %v, %v, want ndx 1", sel, err)
	}
	if echo, err := protocol.ReadSumHead(p.in, p.version); err != nil || echo.Count != head.Count || echo.BLength != head.BLength {
		t.Fatalf("echoed sum head = %+v, %v, want %+v", echo, err, head)
	}
	var d shortSumDelta
	delta := protocol.NewDeltaReader(p.in)
	for {
		data, block, isEnd, err := delta.ReadToken()
		if err != nil {
			t.Fatalf("read delta: %v", err)
		}
		if isEnd {
			break
		}
		if data != nil {
			d.literal += len(data)
			d.rebuilt = append(d.rebuilt, data...)
			continue
		}
		if int(block) >= int(head.Count) {
			t.Fatalf("match of block %d, in a basis of %d", block, head.Count)
		}
		d.blocks = append(d.blocks, block)
		d.rebuilt = append(d.rebuilt, basis[int(block)*blockLength:min((int(block)+1)*blockLength, len(basis))]...)
	}
	sum := make([]byte, 16)
	if _, err := io.ReadFull(p.in, sum); err != nil {
		t.Fatalf("read file sum: %v", err)
	}
	// not fatal, so that the caller says which blocks were matched instead
	if want := protocol.FileChecksum(d.rebuilt, p.sess.checksum, p.version, p.sess.seed); !bytes.Equal(sum, want) {
		t.Errorf("whole-file checksum = %x, want %x of the file the delta makes", sum, want)
	}

	if err := p.sess.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	p.sess.close() // from protocol 30 the last goodbye is still in the mux buffer, and closing sends it
	if err := serverResult(t, p.done); err != nil {
		t.Errorf("server: %v", err)
	}
	return d
}

func TestUpstream_ShortBlockSignatures(t *testing.T) {
	// each change adds zero to both halves of the rolling checksum, so matching these permuted blocks takes the strong sum
	const blockLength = 700
	var blocks [][]byte
	for i := 1; i <= 32; i++ {
		block := bytes.Repeat([]byte("@"), blockLength)
		copy(block[i:], "A>A")
		blocks = append(blocks, block)
	}
	for _, block := range blocks[1:] {
		if got, want := protocol.Checksum1(block), protocol.Checksum1(blocks[0]); got != want {
			t.Fatalf("weak sum of a block = %x, want the %x of the first", got, want)
		}
	}
	basis := bytes.Join(blocks, nil)
	slices.Reverse(blocks)
	reordered := bytes.Join(blocks, nil)

	for _, version := range []int{26, 31} {
		t.Run(fmt.Sprintf("protocol %d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := startSeededPull(t, version, fstest.MapFS{"f": {Data: reordered}})

				// 2 bytes is what is sent below protocol 27, and what a file of this size gets from 27 on
				const width = 2
				seen := map[string]int{}
				for i := 0; i < len(basis); i += blockLength {
					sum := string(p.strongSum(basis[i:i+blockLength], width))
					if j, ok := seen[sum]; ok {
						t.Fatalf("blocks %d and %d have the strong sum %x at %d bytes, which would decide the result", j, i/blockLength, sum, width)
					}
					seen[sum] = i / blockLength
				}

				d := p.pullDelta(t, basis, blockLength, width)
				var want []int32
				for i := int32(31); i >= 0; i-- {
					want = append(want, i)
				}
				if !slices.Equal(d.blocks, want) {
					t.Errorf("the delta matched blocks %v, want %v", d.blocks, want)
				}
				if got := d.matched(basis, blockLength); got != len(reordered) || d.literal != 0 {
					t.Errorf("matched %d bytes with %d literal, want %d matched and none literal", got, d.literal, len(reordered))
				}
				if !bytes.Equal(d.rebuilt, reordered) {
					t.Errorf("the delta makes a file which is not the source (%d bytes, want %d)", len(d.rebuilt), len(reordered))
				}
			})
		})
	}
}

func TestUpstream_RollingChecksumBlocks(t *testing.T) {
	for _, size := range []int{15, 16, 17, 63, 64, 65, 700, 4096} {
		basis := make([]byte, size*4+5)
		for i := range basis {
			basis[i] = byte(i*173 + i/size*71)
		}
		for _, tt := range []struct {
			name string
			src  []byte
		}{
			{"one byte in front", slices.Concat([]byte{0x80}, basis)},
			{"one byte before the short block", slices.Concat(basis[:4*size], []byte{0x80}, basis[4*size:])},
		} {
			t.Run(fmt.Sprintf("%d, %s", size, tt.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := startSeededPull(t, 31, fstest.MapFS{"f": {Data: tt.src}})
					d := p.pullDelta(t, basis, size, 16)
					if want := []int32{0, 1, 2, 3, 4}; !slices.Equal(d.blocks, want) {
						t.Errorf("the delta matched blocks %v, want %v", d.blocks, want)
					}
					if got := d.matched(basis, size); got != len(basis) || d.literal != 1 {
						t.Errorf("matched %d bytes with %d literal, want all %d bytes of the basis matched and the one extra byte literal", got, d.literal, len(basis))
					}
					if !bytes.Equal(d.rebuilt, tt.src) {
						t.Errorf("the delta makes a file which is not the source (%d bytes, want %d)", len(d.rebuilt), len(tt.src))
					}
				})
			})
		}
	}
}
