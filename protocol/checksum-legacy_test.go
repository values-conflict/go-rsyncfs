package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"golang.org/x/crypto/md4"
)

// TestChecksum1HighBytes checks that bytes are summed as *signed* values, as upstream get_checksum1 does.  Every expectation here is worked by hand from that definition.
func TestChecksum1HighBytes(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want uint32
	}{
		{"0xFF is -1", []byte{0xFF}, 0xFFFFFFFF},
		// s1 runs -128, -127 and s2 runs -128, -255
		{"0x80 is -128", []byte{0x80, 0x01}, 0xFF01FF81},
		// four -1s take the unrolled path in upstream: s1 = -4, s2 = -10
		{"four 0xFF", []byte{0xFF, 0xFF, 0xFF, 0xFF}, 0xFFF6FFFC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Checksum1(tt.data); got != tt.want {
				t.Errorf("Checksum1(% x) = %#08x, want %#08x", tt.data, got, tt.want)
			}
		})
	}
}

// TestLegacyMD4 checks that below protocol 27 the MD4 skips the padding block when the input ends exactly on a 64-byte boundary, and is otherwise ordinary MD4 (for inputs under 512 MiB).
func TestLegacyMD4(t *testing.T) {
	const seed = 0x01020304
	for size := 0; size < 300; size++ {
		data := bytes.Repeat([]byte{byte(size)}, size)
		seeded := binary.LittleEndian.AppendUint32(bytes.Clone(data), seed)

		h := md4.New()
		h.Write(seeded)
		standard := h.Sum(nil)

		got := Checksum2(data, "md4", 26, 16, seed, false)
		if boundary := len(seeded)%64 == 0; bytes.Equal(got, standard) == boundary {
			t.Errorf("block sum of %d bytes: got %x, standard MD4 %x, ends on a block boundary: %v", size, got, standard, boundary)
		}
		if got := Checksum2(data, "md4", 27, 16, seed, false); !bytes.Equal(got, standard) {
			t.Errorf("protocol 27 block sum of %d bytes: got %x, want standard MD4 %x", size, got, standard)
		}
	}

	// with nothing to hash and no padding, the digest is MD4's initial state
	if got, want := hex.EncodeToString(Checksum2(nil, "md4", 26, 16, 0, false)), "0123456789abcdeffedcba9876543210"; got != want {
		t.Errorf("legacy MD4 of nothing = %s, want %s", got, want)
	}
}

// TestFileChecksumZeroSeed checks that the pre-30 whole-file sum feeds the seed into the digest even when it is zero (upstream sum_init).
func TestFileChecksumZeroSeed(t *testing.T) {
	h := md4.New()
	h.Write([]byte{0, 0, 0, 0})
	h.Write([]byte("data"))
	if got, want := FileChecksum([]byte("data"), "md4", 29, 0), h.Sum(nil); !bytes.Equal(got, want) {
		t.Errorf("FileChecksum = %x, want %x", got, want)
	}
}
