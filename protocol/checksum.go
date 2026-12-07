package protocol

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"math"

	"golang.org/x/crypto/md4"
)

// Checksum1 computes the rsync rolling checksum (Adler-32-inspired), returning s1 in the low 16 bits and s2 in the high 16 bits.  Bytes are summed as *signed* values, and CHAR_OFFSET is 0 upstream, so no offset is added.
//
// Source: .upstream/checksum.c:303-318, `uint32 get_checksum1(char *buf1, int32 len) ... }`.
func Checksum1(data []byte) uint32 {
	var s1, s2 uint32
	for _, b := range data {
		s1 += uint32(int8(b))
		s2 += s1
	}
	return s1&0xffff | s2<<16
}

// legacyMD4Version is the first protocol whose MD4 is computed correctly; see [legacyMD4].
const legacyMD4Version = 27

// Checksum2 computes the strong block checksum with the checksum seed, returning the first s2Length bytes of the digest.  The seed is a 4-byte little-endian value mixed into the digest only when non-zero.  For MD4 the seed is always appended after the data (hash(data || seed)), and below protocol 27 the MD4 itself is upstream's legacy variant.  For MD5 the seedFix flag (CF_CHKSUM_SEED_FIX negotiated) controls the order: true prepends the seed (hash(seed || data)), false appends it (hash(data || seed)).  SHA-1 always prepends it.
//
// Supported digest names are those of [SupportedChecksums].
//
// Source: .upstream/checksum.c, `void get_checksum2(char *buf, int32 len, char *sum)` -- the MD4 path copies data into a scratch buffer and appends the seed in place, so it is always data-then-seed regardless of proper_seed_order; only the MD5 path branches on it.
func Checksum2(data []byte, digest string, version, s2Length int, seed int32, seedFix bool) []byte {
	var seedBytes []byte
	if seed != 0 {
		seedBytes = binary.LittleEndian.AppendUint32(nil, uint32(seed))
	}
	before, after := []byte(nil), seedBytes

	var h hash.Hash
	switch digest {
	case "md4":
		if version < legacyMD4Version {
			h = newLegacyMD4()
		} else {
			h = md4.New()
		}
	case "md5":
		if seedFix {
			before, after = seedBytes, nil
		}
		h = md5.New()
	case "sha1":
		before, after = seedBytes, nil
		h = sha1.New()
	default:
		// unsupported digest
		return nil
	}
	h.Write(before)
	h.Write(data)
	h.Write(after)
	return truncate(h.Sum(nil), s2Length)
}

// truncate returns at most the first n bytes of sum.
func truncate(sum []byte, n int) []byte {
	return sum[:min(n, len(sum))]
}

// NewFileHash returns the streaming form of the whole-file transfer checksum the sender appends after each delta.  The receiver rebuilds the file, feeds it through this, and compares, so it mirrors upstream's sum_init/sum_update/sum_end for the negotiated protocol version.  From proto 30 on it ignores the seed (a plain digest of the content).  Below that the MD4 context is always fed the seed first (even a zero one), so the digest is MD4(seed || data), and below protocol 27 it is upstream's legacy MD4 variant.
//
// Supported digest names are those of [SupportedChecksums] (only md4 applies below proto 30).
//
// Source: .upstream/checksum.c, `int sum_init(struct name_num_item *nni, int seed)` -- the CSUM_MD4_OLD, CSUM_MD4_BUSTED, and CSUM_MD4_ARCHAIC cases feed the seed in.
func NewFileHash(digest string, version int, seed int32) (hash.Hash, error) {
	var h hash.Hash
	switch digest {
	case "md4":
		if version < legacyMD4Version {
			h = newLegacyMD4()
		} else {
			h = md4.New()
		}
		if version < 30 {
			h.Write(binary.LittleEndian.AppendUint32(nil, uint32(seed)))
		}
	case "md5":
		h = md5.New()
	case "sha1":
		h = sha1.New()
	default:
		return nil, fmt.Errorf("checksum %q not supported", digest)
	}
	return h, nil
}

// FileChecksum is the [NewFileHash] digest of data, or nil for an unsupported digest.
func FileChecksum(data []byte, digest string, version int, seed int32) []byte {
	h, err := NewFileHash(digest, version, seed)
	if err != nil {
		return nil
	}
	h.Write(data)
	return h.Sum(nil)
}

// SupportedChecksums returns the transfer checksums offered in negotiation, in upstream's order of preference (valid_checksums).  The xxHash ones which upstream puts first when it has them are not offered, and goals.md says why.
func SupportedChecksums() []string {
	return []string{"md5", "md4", "sha1"}
}

// SumHead is the checksum header sent before block checksums.
// All fields are int32 LE on the wire.
type SumHead struct {
	Count     int32 // block count (0 = empty file)
	BLength   int32 // block size
	S2Length  int32 // strong hash length (only if proto >= 27)
	Remainder int32 // final partial block size
}

// WriteSumHead writes the SumHead to w in wire format.
// For proto >= 27, all four fields are written (16 bytes).
// For proto < 27, s2length is omitted (12 bytes: count, blength, remainder).
// Source: .upstream/io.c:2302, `void write_sum_head(int f, struct sum_struct *sum)`.
func WriteSumHead(w io.Writer, sh SumHead, version int) error {
	var b [16]byte
	binary.LittleEndian.PutUint32(b[0:4], uint32(sh.Count))
	binary.LittleEndian.PutUint32(b[4:8], uint32(sh.BLength))
	if version >= 27 {
		binary.LittleEndian.PutUint32(b[8:12], uint32(sh.S2Length))
		binary.LittleEndian.PutUint32(b[12:16], uint32(sh.Remainder))
		_, err := w.Write(b[:])
		return err
	}
	// proto < 27: no s2length field
	binary.LittleEndian.PutUint32(b[8:12], uint32(sh.Remainder))
	_, err := w.Write(b[:12])
	return err
}

// maxBlockLength is the peer-supplied block length cap (upstream rsync.h): OLD_MAX_BLOCK_SIZE below proto 30, MAX_BLOCK_SIZE from there on.
func maxBlockLength(version int) int32 {
	if version >= 30 {
		return 1 << 17
	}
	return 1 << 29
}

// MaxStrongHashLength bounds a peer-supplied s2length.  Upstream accepts up to the length of the negotiated digest, but its generator never asks for more than this (upstream SUM_LENGTH).
//
// Source: .upstream/generator.c:748, `int max_s2length = MIN(SUM_LENGTH, xfer_sum_len);`.
const MaxStrongHashLength = 16

// ReadSumHead reads a SumHead from r in wire format, rejecting out-of-range values the way upstream read_sum_head does before any of them are used (a malicious peer's sum struct must fail the connection with a clean error, not corrupt a downstream allocation or hash search).
//
// For proto >= 27, reads all four fields (16 bytes).
// For proto < 27, reads count, blength, remainder (12 bytes); s2length is set to 0.
//
// Source: .upstream/io.c:2240, `void read_sum_head(int f, struct sum_struct *sum)`.
func ReadSumHead(r io.Reader, version int) (SumHead, error) {
	var b [16]byte
	n := 12
	if version >= 27 {
		n = 16
	}
	if _, err := io.ReadFull(r, b[:n]); err != nil {
		return SumHead{}, err
	}

	sh := SumHead{
		Count:     int32(binary.LittleEndian.Uint32(b[0:4])),
		BLength:   int32(binary.LittleEndian.Uint32(b[4:8])),
		Remainder: int32(binary.LittleEndian.Uint32(b[8:12])),
	}
	if version >= 27 {
		sh.S2Length = int32(binary.LittleEndian.Uint32(b[8:12]))
		sh.Remainder = int32(binary.LittleEndian.Uint32(b[12:16]))
	}

	// upstream read_sum_head's validation guards, in wire order
	if sh.Count < 0 {
		return SumHead{}, fmt.Errorf("invalid checksum count %d", sh.Count)
	}
	if sh.BLength < 0 || sh.BLength > maxBlockLength(version) {
		return SumHead{}, fmt.Errorf("invalid block length %d", sh.BLength)
	}
	if sh.Count > 0 && sh.BLength == 0 {
		return SumHead{}, fmt.Errorf("invalid zero block length")
	}
	// the blocks describe the file's contents, and a file length is a varlong30 (int32) -- count*blength past that would overflow any downstream arithmetic on the product
	if sh.BLength > 0 && sh.Count > math.MaxInt32/sh.BLength {
		return SumHead{}, fmt.Errorf("invalid checksum count %d (count*block length exceeds a file length)", sh.Count)
	}
	if version >= 27 && (sh.S2Length < 0 || sh.S2Length > MaxStrongHashLength) {
		return SumHead{}, fmt.Errorf("invalid checksum length %d", sh.S2Length)
	}

	if sh.Remainder < 0 || sh.Remainder > sh.BLength {
		return SumHead{}, fmt.Errorf("invalid remainder length %d", sh.Remainder)
	}

	return sh, nil
}
