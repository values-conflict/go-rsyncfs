package rsyncfs

// Port of the upstream testsuite test protocol/inplace-checksum-bounds.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: with --inplace, hash_search() (match.c) walks an "aligned block" index along behind the file offset so that it can prefer the basis block already sitting at that spot.  The index advanced once per block length without regard to how many blocks the basis had, so a source past 2 GiB against a tiny block length overflowed the signed 32-bit counter.  The fix bounds the index by the block count.
//
// Our implementation: blockSearch.prefer (server-match.go) carries the same bound.  Nothing here needs a huge file to be wrong: an unbounded index runs off the end of the block table as soon as a match lies more block lengths into the source than the basis has blocks.
//
// Oracle: a one-block basis, and a source which holds that block at the start and again far beyond it.  The transfer completes under the read deadline without a panic, both occurrences are matched (the first pins the block, so it stays usable after the output has passed it), everything else is literal, and the stream reconstructs the source.

import (
	"bytes"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestUpstream_InplaceChecksumBounds(t *testing.T) {
	block := dupBlock(0, 100)
	src := make([]byte, 1<<20)
	copy(src, block)
	copy(src[len(src)-2*len(block):], block)

	rebuilt, fileSum, seed, matched, literal := runDupChainTransfer(t, src, block, "--inplace")
	if !bytes.Equal(rebuilt, src) {
		t.Fatalf("reconstructed %d bytes, want %d", len(rebuilt), len(src))
	}
	if want := 2 * len(block); matched != want || literal != len(src)-want {
		t.Errorf("matched %d bytes / %d literal, want %d / %d", matched, literal, want, len(src)-want)
	}
	if want := protocol.FileChecksum(src, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("whole-file checksum = %x, want %x", fileSum, want)
	}
}
