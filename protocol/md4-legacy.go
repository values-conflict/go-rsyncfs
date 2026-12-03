package protocol

import (
	"encoding/binary"
	"math/bits"
)

// legacyMD4 is rsync's MD4 as computed below protocol 27 (upstream CSUM_MD4_BUSTED and CSUM_MD4_ARCHAIC), as a [hash.Hash].  It differs from real MD4 in two ways: an input ending exactly on a 64-byte boundary is never padded, so its digest is the bare compression state; and the padding records only the low 32 bits of the bit count.  The standard digest exposes neither the state nor the padding, hence this implementation.
//
// Source: .upstream/lib/mdfour.c, `void mdfour_update(md_context *md, const uchar *in, uint32 length)` and `static void mdfour_tail(const uchar *in, uint32 length)`.
type legacyMD4 struct {
	state [4]uint32
	block [64]byte
	used  int
	total uint64
}

func newLegacyMD4() *legacyMD4 {
	h := &legacyMD4{}
	h.Reset()
	return h
}

func (h *legacyMD4) Reset() {
	*h = legacyMD4{state: [4]uint32{0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476}}
}

func (h *legacyMD4) Size() int      { return 16 }
func (h *legacyMD4) BlockSize() int { return 64 }

func (h *legacyMD4) Write(p []byte) (int, error) {
	n := len(p)
	h.total += uint64(n)
	for len(p) > 0 {
		c := copy(h.block[h.used:], p)
		h.used += c
		p = p[c:]
		if h.used == len(h.block) {
			md4Block(&h.state, h.block[:])
			h.used = 0
		}
	}
	return n, nil
}

// Sum appends the digest of what has been written so far to b, leaving the hash able to take more.
func (h *legacyMD4) Sum(b []byte) []byte {
	state := h.state
	if h.used > 0 {
		var tail [128]byte
		copy(tail[:], h.block[:h.used])
		tail[h.used] = 0x80
		end := 64
		if h.used > 55 {
			end = 128
		}
		binary.LittleEndian.PutUint32(tail[end-8:], uint32(h.total<<3))
		for off := 0; off < end; off += 64 {
			md4Block(&state, tail[off:off+64])
		}
	}
	for _, v := range state {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

// md4Block is the MD4 compression function (RFC 1320) over one 64-byte block.
func md4Block(state *[4]uint32, block []byte) {
	var x [16]uint32
	for i := range x {
		x[i] = binary.LittleEndian.Uint32(block[i*4:])
	}
	a, b, c, d := state[0], state[1], state[2], state[3]

	rounds := [3]struct {
		mix    func(x, y, z uint32) uint32
		add    uint32
		order  [16]int
		shifts [4]int
	}{
		{
			mix:    func(x, y, z uint32) uint32 { return x&y | ^x&z },
			order:  [16]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			shifts: [4]int{3, 7, 11, 19},
		},
		{
			mix:    func(x, y, z uint32) uint32 { return x&y | x&z | y&z },
			add:    0x5a827999,
			order:  [16]int{0, 4, 8, 12, 1, 5, 9, 13, 2, 6, 10, 14, 3, 7, 11, 15},
			shifts: [4]int{3, 5, 9, 13},
		},
		{
			mix:    func(x, y, z uint32) uint32 { return x ^ y ^ z },
			add:    0x6ed9eba1,
			order:  [16]int{0, 8, 4, 12, 2, 10, 6, 14, 1, 9, 5, 13, 3, 11, 7, 15},
			shifts: [4]int{3, 9, 11, 15},
		},
	}
	for _, r := range rounds {
		for i, k := range r.order {
			a = bits.RotateLeft32(a+r.mix(b, c, d)+x[k]+r.add, r.shifts[i%4])
			a, b, c, d = d, a, b, c
		}
	}

	state[0] += a
	state[1] += b
	state[2] += c
	state[3] += d
}
