package rsyncfs

import (
	"bytes"
	"fmt"
	"io"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// blockSum is one client-supplied block checksum pair from a sum struct.
// len is blength except for the final partial block, which uses remainder.
type blockSum struct {
	sum2 []byte // first, so that the struct has no padding: there can be millions
	sum1 uint32
	len  int32
}

const (
	// maxSumBlocks bounds a peer-supplied block count: upstream bounds the same table with its allocation limit (1GiB by default), and this is comfortably within that
	maxSumBlocks = 1 << 24

	// below protocol 27 the strong sum length is not on the wire: upstream SHORT_SUM_LENGTH the first time a file is sent, SUM_LENGTH when it is requested again
	shortSumLength = 2
	fullSumLength  = 16

	// deltaChunkSize is the max literal data per wire token (upstream CHUNK_SIZE, 32KB)
	deltaChunkSize = 32 * 1024

	// sumSlabSize is how much memory is taken at a time for the strong sums of a client's blocks
	sumSlabSize = 64 * 1024
)

// receiveSums reads the generator's sum head and, when count > 0, the per-block checksums (upstream receive_sums).  The head's field values are already validated by protocol.ReadSumHead's read_sum_head guards.  resend reports whether this file has been sent on this connection before.
func (st *transferState) receiveSums(resend bool) (protocol.SumHead, []blockSum, error) {
	sh, err := protocol.ReadSumHead(st.in, st.ver)
	if err != nil {
		return protocol.SumHead{}, nil, fmt.Errorf("read sum head: %w", err)
	}
	// the window which the file is read through takes memory in proportion to this, so it is for the caller of the Server to say how much a client may ask for, and a client which asks for more is told so
	if sh.BLength > st.maxBlock {
		return protocol.SumHead{}, nil, st.refuse(fmt.Sprintf("block length %d is longer than this server takes (%d)", sh.BLength, st.maxBlock))
	}
	if sh.Count > maxSumBlocks {
		return protocol.SumHead{}, nil, fmt.Errorf("invalid checksum count %d (limit %d)", sh.Count, maxSumBlocks)
	}
	s2len := sh.S2Length
	if st.ver < 27 {
		s2len = shortSumLength
		if resend {
			s2len = fullSumLength
		}
	}
	// the table grows as blocks actually arrive, so the claimed count never sizes an allocation, and the strong sums are cut from slabs rather than allocated one by one
	var sums []blockSum
	slab := []byte{}
	for i := range sh.Count {
		s1, err := protocol.ReadInt32(st.in)
		if err != nil {
			return protocol.SumHead{}, nil, fmt.Errorf("read block sum1 %d: %w", i, err)
		}
		if len(slab) < int(s2len) {
			slab = make([]byte, max(sumSlabSize, int(s2len)))
		}
		s2 := slab[:s2len:s2len]
		slab = slab[s2len:]
		if _, err := io.ReadFull(st.in, s2); err != nil {
			return protocol.SumHead{}, nil, fmt.Errorf("read block sum2 %d: %w", i, err)
		}
		sums = append(sums, blockSum{sum1: uint32(s1), sum2: s2, len: sh.BLength})
	}
	if sh.Remainder != 0 && len(sums) > 0 {
		sums[len(sums)-1].len = sh.Remainder
	}
	return sh, sums, nil
}

// matchSums streams the delta for src (upstream match_sums with do_compression == CPRES_NONE): when the client supplied block checksums, hash_search emits match tokens and literal fills; otherwise the whole file goes out as 32KB literal chunks.  The stream ends with the int32(0) token and the whole-file checksum.
func (st *transferState) matchSums(src *fileWindow, sh protocol.SumHead, sums []blockSum) error {
	dw := protocol.NewDeltaWriter(st.out)

	if src.size > 0 && len(sums) > 0 {
		if err := st.hashSearch(dw, src, sh.BLength, sums); err != nil {
			return err
		}
	} else {
		// whole-file literal (upstream match_sums else branch: matched(...,-2) per chunk, then matched(len, -1))
		if err := sendLiteralFill(dw, src, 0, src.size); err != nil {
			return err
		}
	}
	if err := dw.WriteEnd(); err != nil {
		return fmt.Errorf("send end token: %w", err)
	}

	// whole-file checksum (upstream sum_end + write_buf file_sum)
	_, err := st.out.Write(src.checksum())
	return err
}

// maxChainLen caps the candidates in one weak-checksum chain that are compared at a single offset (upstream MAX_CHAIN_LEN in match.c): a weak checksum that collides on thousands of basis blocks -- common in disk/VM images, and trivial for a malicious peer to craft -- must not turn the search into an O(file size x chain length) scan.  Candidates past the cap are skipped and their data goes out literal, so the result is always correct; only the transfer size is (slightly) affected (https://github.com/RsyncProject/rsync/issues/217 / CVE-2026-119741).
const maxChainLen = 1024

// rolling is the two halves of the rolling checksum over a window which slides along the data (upstream's s1 and s2 in hash_search).  Both halves are only meaningful modulo 2^16, and the window's bytes are signed (see [protocol.Checksum1]).
type rolling struct {
	s1, s2 uint32
	n      int // window length
}

// newRolling computes the checksum of the window of at most length bytes starting at offset.
func newRolling(src *fileWindow, offset int64, length int) rolling {
	n := int(max(0, min(int64(length), src.size-offset)))
	sum := protocol.Checksum1(src.bytes(offset, n))
	return rolling{s1: sum & 0xffff, s2: sum >> 16, n: n}
}

// value packs the halves the way get_checksum1 does.
func (r rolling) value() uint32 { return r.s1&0xffff | r.s2<<16 }

// roll advances the window which starts at offset by one byte, shrinking it once it reaches the end of the data.
func (r *rolling) roll(src *fileWindow, offset int64) {
	// the byte leaving the window, and the one entering it if there is one
	more := offset+int64(r.n) < src.size
	span := 1
	if more {
		span = r.n + 1
	}
	view := src.bytes(offset, span)
	out := uint32(int8(view[0]))
	r.s1 -= out
	r.s2 -= uint32(r.n) * out
	if more {
		r.s1 += uint32(int8(view[r.n]))
		r.s2 += r.s1
	} else {
		r.n--
	}
}

// blockSearch is the state of upstream's hash_search which outlives one offset: the basis blocks arranged by weak checksum, and the preferences carried from match to match.
type blockSearch struct {
	st    *transferState
	src   *fileWindow
	blen  int
	sums  []blockSum
	table []int32 // by hash of the weak checksum: the head of a chain of block indices, or -1
	chain []int32

	// wanted is the block which would follow on from the last match
	wanted int

	// for a client rebuilding in place (upstream updating_basis_file): the basis block boundary at or after the offset, and which blocks are pinned where they are by having been matched at their own offset (SUMFLG_SAME_OFFSET)
	alignedOffset int64
	alignedBlock  int
	pinned        []bool
}

// window is a stretch of the source being looked up: where it starts, how long it is, and its checksums (the strong one computed only once needed).
type window struct {
	offset int64
	length int
	weak   uint32
	strong []byte
}

// strongSum returns the strong checksum of the window, which depends on nothing but the window, so is computed once however many candidates are compared with it (upstream done_csum2).
func (b *blockSearch) strongSum(w *window, length int) []byte {
	if w.strong == nil {
		w.strong = protocol.Checksum2(b.src.bytes(w.offset, w.length), b.st.checksum, b.st.ver, length, b.st.seed, b.st.seedFix)
	}
	return w.strong
}

// matches reports whether block i has the contents of the window.
func (b *blockSearch) matches(w *window, i int) bool {
	s := b.sums[i]
	return s.sum1 == w.weak && int(s.len) == w.length && bytes.Equal(b.strongSum(w, len(s.sum2)), s.sum2)
}

// usable reports whether block i can still be copied by a client which has reconstructed up to offset.
func (b *blockSearch) usable(i int, offset int64) bool {
	return !b.st.req.inplace || int64(i)*int64(b.blen) >= offset || b.pinned[i]
}

// unlink removes block i, which block prev points at (-1: the head of the entry's chain), returning the block after it.
func (b *blockSearch) unlink(entry, prev, i int) int {
	if prev < 0 {
		b.table[entry] = b.chain[i]
	} else {
		b.chain[prev] = b.chain[i]
	}
	return int(b.chain[i])
}

// weakHash folds a weak checksum into the table index (upstream SUM2HASH2 with the traditional 64K table).
func weakHash(sum uint32) int { return int((sum&0xffff + sum>>16) & 0xffff) }

// find walks the chain for the window, returning the first block with its contents or -1, and how many candidates had the right weak checksum and length.
func (b *blockSearch) find(w *window) (found, candidates int) {
	entry := weakHash(w.weak)
	var lastFalse []byte // sum2 of the last false alarm at this offset
	lastFalsePinned := false
	prev := -1 // the chain block which currently points at i (-1: the table head)
	for i := int(b.table[entry]); i >= 0; {
		s := b.sums[i]
		// a client rebuilding in place has overwritten the blocks before this offset, and offsets only advance, so unless pinned they leave the chain for good
		if !b.usable(i, w.offset) {
			i = b.unlink(entry, prev, i)
			continue
		}
		if s.sum1 != w.weak || int(s.len) != w.length {
			prev, i = i, int(b.chain[i])
			continue
		}
		// a duplicate of the strong digest that just failed: unlink it from the chain so it cannot burn the per-offset budget again at later offsets (upstream last_false_sum2 unlink, https://github.com/RsyncProject/rsync/issues/1115); a pinned block is only given up in favor of another pinned one
		if lastFalse != nil && (!b.isPinned(i) || lastFalsePinned) && bytes.Equal(s.sum2, lastFalse) {
			i = b.unlink(entry, prev, i)
			continue
		}
		// chain cap: give up on this offset past maxChainLen same-weak-checksum candidates (see maxChainLen)
		if candidates++; candidates > maxChainLen {
			break
		}
		if b.matches(w, i) {
			return i, candidates
		}
		lastFalse, lastFalsePinned = s.sum2, b.isPinned(i)
		prev, i = i, int(b.chain[i])
	}
	return -1, candidates
}

func (b *blockSearch) isPinned(i int) bool { return b.pinned != nil && b.pinned[i] }

// prefer improves on the found block, which has the contents of the window, and may move the window forward to do so.  The result is the block to use and the window it matches.
func (b *blockSearch) prefer(w window, found int) (window, int) {
	// in place, the best possible match is the block already at this spot
	if b.st.req.inplace {
		for b.alignedOffset < w.offset && b.alignedBlock < len(b.sums) {
			b.alignedOffset += int64(b.blen)
			b.alignedBlock++
		}
		// a window of zeros may also be realigned to a zero block a little further on
		atBoundary := w.offset == b.alignedOffset || w.weak == 0 && w.length == b.blen && b.alignedOffset+int64(w.length) <= b.src.size
		if atBoundary && b.alignedBlock < len(b.sums) && (found == b.alignedBlock || b.matches(&w, b.alignedBlock)) {
			found = b.alignedBlock
			ok := true
			if w.offset != b.alignedOffset {
				aligned := window{offset: b.alignedOffset, length: w.length, weak: protocol.Checksum1(b.src.bytes(b.alignedOffset, w.length))}
				if ok = b.matches(&aligned, found); ok {
					w = aligned
				}
			}
			if ok {
				b.pinned[found] = true
				b.wanted = found
			}
		}
	}
	// otherwise prefer the block following on from the last one, which keeps matches adjacent
	if found != b.wanted && b.wanted < len(b.sums) && b.usable(b.wanted, w.offset) && b.matches(&w, b.wanted) {
		found = b.wanted
	}
	b.wanted = found + 1
	return w, found
}

// hashSearch walks src with the rolling checksum, looking each block up in the client's checksum table, and emits match tokens or literal data (upstream hash_search with do_compression == CPRES_NONE, including the 3.5.2 collision-flood bounds: the per-offset chain cap, the skip-forward on consecutive weak collisions, and the duplicate-sum2 unlinking that keeps buried matches reachable).
func (st *transferState) hashSearch(dw *protocol.DeltaWriter, src *fileWindow, blen int32, sums []blockSum) error {
	const tableSize = 1 << 16
	b := &blockSearch{st: st, src: src, blen: int(blen), sums: sums, table: make([]int32, tableSize), chain: make([]int32, len(sums))}
	if st.req.inplace {
		b.pinned = make([]bool, len(sums))
	}
	for i := range b.table {
		b.table[i] = -1
	}
	for i, s := range sums {
		entry := weakHash(s.sum1)
		b.chain[i] = b.table[entry]
		b.table[entry] = int32(i)
	}

	sum := newRolling(src, 0, b.blen)
	offset := int64(0)
	end := src.size + 1 - int64(sums[len(sums)-1].len)
	lastMatch := int64(0)
	consecutiveFalse := 0

	for {
		// nothing before the unsent data is looked at again
		src.release(min(lastMatch, offset))
		w := window{offset: offset, length: int(min(int64(b.blen), src.size-offset)), weak: sum.value()}
		found, candidates := b.find(&w)

		if found >= 0 {
			consecutiveFalse = 0
			w, found = b.prefer(w, found)
			// literal fill up to the match, then the match token
			if err := sendLiteralFill(dw, src, lastMatch, w.offset); err != nil {
				return err
			}
			if err := dw.WriteMatch(int32(found)); err != nil {
				return fmt.Errorf("send match token: %w", err)
			}
			// upstream recomputes the checksum at offset+L-1 and then rolls one byte, so the next window starts at the match end
			lastMatch = w.offset + int64(sums[found].len)
			offset = lastMatch - 1
			sum = newRolling(src, offset, b.blen)
			sum.roll(src, offset)
		} else {
			// no match; when the offset weak-collided (forcing a strong checksum) or tripped the chain cap, and that has held for four consecutive offsets, skip the rest of the window instead of rolling a byte at a time, so a collision run costs O(file size / block length) rather than O(file size) (upstream consecutive_false_offsets); the skipped data is sent literal; no match can be lost except one that starts strictly inside the skipped run
			if w.strong != nil || candidates > maxChainLen {
				if consecutiveFalse++; consecutiveFalse >= 4 && sum.n > 1 {
					if skip := min(int64(sum.n-1), end-1-offset); skip > 0 {
						offset += skip
						sum = newRolling(src, offset, b.blen)
					}
					consecutiveFalse = 3
				}
			} else {
				consecutiveFalse = 0
			}
			sum.roll(src, offset)
			// early literal flush (upstream "match early" optimization)
			if offset-lastMatch >= int64(b.blen)+deltaChunkSize && end-offset > deltaChunkSize {
				if err := sendLiteralFill(dw, src, lastMatch, offset-int64(b.blen)); err != nil {
					return err
				}
				lastMatch = offset - int64(b.blen)
			}
		}
		offset++
		if offset >= end {
			break
		}
	}

	// trailing literal (upstream matched(f, s, buf, len, -1); the end token itself is written by matchSums)
	return sendLiteralFill(dw, src, lastMatch, src.size)
}

// sendLiteralFill writes the bytes of src from a to b as literal tokens without a trailing token, matching upstream simple_send_token's data-only (-2) path.  Nothing before b is wanted afterwards.
func sendLiteralFill(dw *protocol.DeltaWriter, src *fileWindow, a, b int64) error {
	for a < b {
		n := int(min(b-a, deltaChunkSize))
		if err := dw.WriteLiteral(src.bytes(a, n)); err != nil {
			return fmt.Errorf("send literal data: %w", err)
		}
		a += int64(n)
		src.release(a)
	}
	return nil
}
