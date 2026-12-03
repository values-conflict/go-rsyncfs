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
	sum1 uint32
	sum2 []byte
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
)

// receiveSums reads the generator's sum head and, when count > 0, the per-block checksums (upstream receive_sums).  The head's field values are already validated by protocol.ReadSumHead's read_sum_head guards.  resend reports whether this file has been sent on this connection before.
func (st *transferState) receiveSums(resend bool) (protocol.SumHead, []blockSum, error) {
	sh, err := protocol.ReadSumHead(st.in, st.ver)
	if err != nil {
		return protocol.SumHead{}, nil, fmt.Errorf("read sum head: %w", err)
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
	// the table grows as blocks actually arrive, so the claimed count never sizes an allocation
	var sums []blockSum
	for i := range sh.Count {
		s1, err := protocol.ReadInt32(st.in)
		if err != nil {
			return protocol.SumHead{}, nil, fmt.Errorf("read block sum1 %d: %w", i, err)
		}
		s2 := make([]byte, s2len)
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

// matchSums streams the delta for data (upstream match_sums with do_compression == CPRES_NONE): when the client supplied block checksums, hash_search emits match tokens and literal fills; otherwise the whole file goes out as 32KB literal chunks.  The stream ends with the int32(0) token and the whole-file checksum.
func (st *transferState) matchSums(data []byte, sh protocol.SumHead, sums []blockSum) error {
	dw := protocol.NewDeltaWriter(st.out)

	if len(data) > 0 && len(sums) > 0 {
		if err := st.hashSearch(dw, data, sh.BLength, sums); err != nil {
			return err
		}
	} else {
		// whole-file literal, 32KB chunks (upstream match_sums else branch: matched(...,-2) per chunk, then matched(len, -1))
		if err := dw.WriteLiteral(data); err != nil {
			return fmt.Errorf("send literal data: %w", err)
		}
	}
	if err := dw.WriteEnd(); err != nil {
		return fmt.Errorf("send end token: %w", err)
	}

	// whole-file checksum (upstream sum_end + write_buf file_sum)
	_, err := st.out.Write(protocol.FileChecksum(data, st.checksum, st.ver, st.seed))
	return err
}

// maxChainLen caps the candidates in one weak-checksum chain that are compared at a single offset (upstream MAX_CHAIN_LEN in match.c): a weak checksum that collides on thousands of basis blocks -- common in disk/VM images, and trivial for a malicious peer to craft -- must not turn the search into an O(file size x chain length) scan.  Candidates past the cap are skipped and their data goes out literal, so the result is always correct; only the transfer size is (slightly) affected (issue #217 / CVE-2026-119741).
const maxChainLen = 1024

// rolling is the two halves of the rolling checksum over a window which slides along the data (upstream's s1 and s2 in hash_search).  Both halves are only meaningful modulo 2^16, and the window's bytes are signed (see [protocol.Checksum1]).
type rolling struct {
	s1, s2 uint32
	n      int // window length
}

// newRolling computes the checksum of the window of at most length bytes starting at offset.
func newRolling(data []byte, offset, length int) rolling {
	n := max(0, min(length, len(data)-offset))
	sum := protocol.Checksum1(data[offset : offset+n])
	return rolling{s1: sum & 0xffff, s2: sum >> 16, n: n}
}

// value packs the halves the way get_checksum1 does.
func (r rolling) value() uint32 { return r.s1&0xffff | r.s2<<16 }

// roll advances the window which starts at offset by one byte, shrinking it once it reaches the end of the data.
func (r *rolling) roll(data []byte, offset int) {
	out := uint32(int8(data[offset]))
	r.s1 -= out
	r.s2 -= uint32(r.n) * out
	if offset+r.n < len(data) {
		r.s1 += uint32(int8(data[offset+r.n]))
		r.s2 += r.s1
	} else {
		r.n--
	}
}

// blockSearch is the state of upstream's hash_search which outlives one offset: the basis blocks arranged by weak checksum, and the preferences carried from match to match.
type blockSearch struct {
	st    *transferState
	data  []byte
	blen  int
	sums  []blockSum
	table []int32 // by hash of the weak checksum: the head of a chain of block indices, or -1
	chain []int32

	// wanted is the block which would follow on from the last match
	wanted int

	// for a client rebuilding in place (upstream updating_basis_file): the basis block boundary at or after the offset, and which blocks are pinned where they are by having been matched at their own offset (SUMFLG_SAME_OFFSET)
	alignedOffset, alignedBlock int
	pinned                      []bool
}

// window is a stretch of the source being looked up: where it starts, how long it is, and its checksums (the strong one computed only once needed).
type window struct {
	offset, length int
	weak           uint32
	strong         []byte
}

// strongSum returns the strong checksum of the window, which depends on nothing but the window, so is computed once however many candidates are compared with it (upstream done_csum2).
func (b *blockSearch) strongSum(w *window, length int) []byte {
	if w.strong == nil {
		w.strong = protocol.Checksum2(b.data[w.offset:w.offset+w.length], b.st.checksum, b.st.ver, length, b.st.seed, b.st.seedFix)
	}
	return w.strong
}

// matches reports whether block i has the contents of the window.
func (b *blockSearch) matches(w *window, i int) bool {
	s := b.sums[i]
	return s.sum1 == w.weak && int(s.len) == w.length && bytes.Equal(b.strongSum(w, len(s.sum2)), s.sum2)
}

// usable reports whether block i can still be copied by a client which has reconstructed up to offset.
func (b *blockSearch) usable(i, offset int) bool {
	return !b.st.req.inplace || i*b.blen >= offset || b.pinned[i]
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
		// a duplicate of the strong digest that just failed: unlink it from the chain so it cannot burn the per-offset budget again at later offsets (upstream last_false_sum2 unlink, issue #1115); a pinned block is only given up in favor of another pinned one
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
			b.alignedOffset += b.blen
			b.alignedBlock++
		}
		// a window of zeros may also be realigned to a zero block a little further on
		atBoundary := w.offset == b.alignedOffset || w.weak == 0 && w.length == b.blen && b.alignedOffset+w.length <= len(b.data)
		if atBoundary && b.alignedBlock < len(b.sums) && (found == b.alignedBlock || b.matches(&w, b.alignedBlock)) {
			found = b.alignedBlock
			ok := true
			if w.offset != b.alignedOffset {
				aligned := window{offset: b.alignedOffset, length: w.length, weak: protocol.Checksum1(b.data[b.alignedOffset : b.alignedOffset+w.length])}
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

// hashSearch walks data with the rolling checksum, looking each block up in the client's checksum table, and emits match tokens or literal data (upstream hash_search with do_compression == CPRES_NONE, including the 3.5.2 collision-flood bounds: the per-offset chain cap, the skip-forward on consecutive weak collisions, and the duplicate-sum2 unlinking that keeps buried matches reachable).
func (st *transferState) hashSearch(dw *protocol.DeltaWriter, data []byte, blen int32, sums []blockSum) error {
	const tableSize = 1 << 16
	b := &blockSearch{st: st, data: data, blen: int(blen), sums: sums, table: make([]int32, tableSize), chain: make([]int32, len(sums))}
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

	sum := newRolling(data, 0, b.blen)
	offset := 0
	end := len(data) + 1 - int(sums[len(sums)-1].len)
	lastMatch := 0
	consecutiveFalse := 0

	for {
		w := window{offset: offset, length: min(b.blen, len(data)-offset), weak: sum.value()}
		found, candidates := b.find(&w)

		if found >= 0 {
			consecutiveFalse = 0
			w, found = b.prefer(w, found)
			// literal fill up to the match, then the match token
			if err := sendLiteralFill(dw, data, lastMatch, w.offset); err != nil {
				return err
			}
			if err := dw.WriteMatch(int32(found)); err != nil {
				return fmt.Errorf("send match token: %w", err)
			}
			// upstream recomputes the checksum at offset+L-1 and then rolls one byte, so the next window starts at the match end
			lastMatch = w.offset + int(sums[found].len)
			offset = lastMatch - 1
			sum = newRolling(data, offset, b.blen)
			sum.roll(data, offset)
		} else {
			// no match; when the offset weak-collided (forcing a strong checksum) or tripped the chain cap, and that has held for four consecutive offsets, skip the rest of the window instead of rolling a byte at a time, so a collision run costs O(file size / block length) rather than O(file size) (upstream consecutive_false_offsets); the skipped data is sent literal; no match can be lost except one that starts strictly inside the skipped run
			if w.strong != nil || candidates > maxChainLen {
				if consecutiveFalse++; consecutiveFalse >= 4 && sum.n > 1 {
					if skip := min(sum.n-1, end-1-offset); skip > 0 {
						offset += skip
						sum = newRolling(data, offset, b.blen)
					}
					consecutiveFalse = 3
				}
			} else {
				consecutiveFalse = 0
			}
			sum.roll(data, offset)
			// early literal flush (upstream "match early" optimization)
			if offset-lastMatch >= b.blen+deltaChunkSize && end-offset > deltaChunkSize {
				if err := sendLiteralFill(dw, data, lastMatch, offset-b.blen); err != nil {
					return err
				}
				lastMatch = offset - b.blen
			}
		}
		offset++
		if offset >= end {
			break
		}
	}

	// trailing literal (upstream matched(f, s, buf, len, -1); the end token itself is written by matchSums)
	return sendLiteralFill(dw, data, lastMatch, len(data))
}

// sendLiteralFill writes data[a:b] as literal tokens without a trailing token, matching upstream simple_send_token's data-only (-2) path.
func sendLiteralFill(dw *protocol.DeltaWriter, data []byte, a, b int) error {
	if b <= a {
		return nil
	}
	if err := dw.WriteLiteral(data[a:b]); err != nil {
		return fmt.Errorf("send literal data: %w", err)
	}
	return nil
}
