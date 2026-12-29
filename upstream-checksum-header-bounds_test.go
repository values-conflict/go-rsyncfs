package rsyncfs

// Port of the upstream testsuite test protocol/checksum-header-bounds.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: hash_search() (match.c) prefers the block which follows on from the last match, so that matches stay adjacent, and the check which does that (check_want_i) substituted that block after the weak and strong sums had matched without checking that its length was the window's, as the main chain loop and the aligned-block path do.  A hostile generator forges a sum head for a one byte file: two blocks, a block length of two and a remainder of one, a strong sum length of zero (so that the strong sums compare equal), and the file's own weak sum for both.  Block 1 (one byte) matches at offset 0, and the substitution trades it for block 0 (two bytes), after which the offset runs past the end of the file and map_ptr() returns NULL.
//
// Our implementation: blockSearch.prefer (server-match.go) substitutes the wanted block only if matches says it has the window's contents, and matches compares the block's length with the window's.  Go has no NULL to meet, but the same substitution would send a token for a block longer than the data, which a client rebuilds into a longer file than the source.
//
// Oracle: with the forged sum head the delta is one match token for block 1 (the block of the right length) and nothing else, both for a client which rebuilds in place (which has the other preference of its own to give up) and for one which does not, and applying it gives back the source.

import (
	"bytes"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestUpstream_ChecksumHeaderBounds(t *testing.T) {
	t.Parallel()
	src := []byte("x")
	// what the client really holds: blocks of two bytes and the remainder, of which the generator vouches for the first with the weak sum of the source
	basis := []byte("xyx")
	weak := protocol.Checksum1(src)
	sh := protocol.SumHead{Count: 2, BLength: int32(len(src)) + 1, S2Length: 0, Remainder: int32(len(src))}
	sums := []blockSum{
		{sum2: []byte{}, sum1: weak, len: sh.BLength},   // block 0: a whole block, which the one byte of the file cannot be
		{sum2: []byte{}, sum1: weak, len: sh.Remainder}, // block 1: the remainder, of the file's length
	}
	for _, inplace := range []bool{false, true} {
		name := "rebuilding to a new file"
		if inplace {
			name = "rebuilding in place"
		}
		t.Run(name, func(t *testing.T) {
			delta := deltaOf(t, windowOn(t, src, sh.BLength), sh, sums, inplace)
			tokens, err := protocol.ParseDeltaStream(bytes.NewReader(delta))
			if err != nil {
				t.Fatalf("ParseDeltaStream: %v", err)
			}
			if len(tokens) != 1 || tokens[0].Literal != nil || tokens[0].BlockIdx != 1 {
				t.Fatalf("delta = %+v, want one match token for block 1", tokens)
			}
			if got := rebuild(t, delta, basis, int(sh.BLength), inplace); !bytes.Equal(got, src) {
				t.Errorf("rebuilt %q, want %q", got, src)
			}
		})
	}
}
