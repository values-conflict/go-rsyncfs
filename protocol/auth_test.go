package protocol

import (
	"encoding/hex"
	"testing"
)

// TestAuthHashSHA compares against what sha1sum and friends give for the password followed by the challenge.
func TestAuthHashSHA(t *testing.T) {
	for digest, want := range map[string]string{
		"sha1":   "cc0ac703ba6810791d6b8c606778e846b13dc8d5",
		"sha256": "2c27c877255d456632f16dad714c54f22a9cd84d95773017c5542ceb6dfaacd3",
		"sha512": "7894ae451e09cd1ea97a9dc8697940a9700dc91b516bbcdbae3dd1653d1ca2172088bdccdfa0877c8a20ba2e0968f4548312f5b8c155055f1e084722749f7cb4",
	} {
		got, err := AuthHash(digest, "password", "challenge")
		if err != nil || hex.EncodeToString(got) != want {
			t.Errorf("AuthHash(%s) = %x, %v; want %s", digest, got, err, want)
		}
	}
}

func TestSupportedAuthDigests(t *testing.T) {
	for _, digest := range SupportedAuthDigests() {
		if _, err := AuthHash(digest, "password", "challenge"); err != nil {
			t.Errorf("AuthHash(%s): %v", digest, err)
		}
	}
}

// TestChecksumSHA1 checks that SHA-1 prepends the seed to a block sum whichever seed order was negotiated, and leaves the whole-file sum unseeded (upstream get_checksum2 and sum_init).
func TestChecksumSHA1(t *testing.T) {
	const seeded, plain = "8eeb445cd7ee1108d77d066d05076de63cde30ec", "25f3469cb1368a8182766fb5c95ecc489a322cbc"
	for _, seedFix := range []bool{false, true} {
		if got := hex.EncodeToString(Checksum2([]byte("hello block"), "sha1", 31, 20, 0x04030201, seedFix)); got != seeded {
			t.Errorf("Checksum2(seedFix %v) = %s, want %s", seedFix, got, seeded)
		}
	}
	if got := hex.EncodeToString(Checksum2([]byte("hello block"), "sha1", 31, 16, 0, true)); got != plain[:32] {
		t.Errorf("Checksum2 without a seed, truncated = %s, want %s", got, plain[:32])
	}
	if got := hex.EncodeToString(FileChecksum([]byte("hello block"), "sha1", 31, 0x04030201)); got != plain {
		t.Errorf("FileChecksum = %s, want %s", got, plain)
	}
	for _, digest := range SupportedChecksums() {
		if _, err := NewFileHash(digest, 31, 0); err != nil {
			t.Errorf("NewFileHash(%s): %v", digest, err)
		}
	}
}
