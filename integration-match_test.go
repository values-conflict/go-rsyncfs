package rsyncfs

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// matchScenarios are pairs of source and basis files which exercise the choices the block matcher makes.
func matchScenarios() map[string][2][]byte {
	rng := rand.New(rand.NewSource(0x3a7c))
	random := func(n int) []byte {
		b := make([]byte, n)
		rng.Read(b)
		return b
	}
	big := random(200000)
	zeros := make([]byte, 100000)
	record := random(700)
	repeated := bytes.Repeat(record, 150)
	// runs of zeros between runs of data, as in a disk image
	sparse := slices.Concat(zeros[:30000], big[:20000], zeros[:45000], big[20000:30000], zeros[:5000])
	shuffled := slices.Concat(big[100000:150000], big[:50000], big[150000:], big[50000:100000])
	return map[string][2][]byte{
		"insertion":       {slices.Concat(big[:90000], []byte("inserted"), big[90000:]), big},
		"deletion":        {slices.Concat(big[:90000], big[90100:]), big},
		"shuffled":        {shuffled, big},
		"appended":        {big, big[:150000]},
		"truncated":       {big[:150000], big},
		"zeros":           {zeros, zeros[:80000]},
		"repeated record": {slices.Concat(repeated[:35000], []byte("x"), repeated), repeated},
		"sparse shifted":  {slices.Concat([]byte("header"), sparse), sparse},
		"sparse moved":    {sparse, slices.Concat(zeros[:10000], sparse)},
	}
}

// TestIntegration_RsyncClientMatching compares how much our Server and a real daemon send as block matches for the same source and basis: our matcher is a port of upstream's, so for each case they should agree.
func TestIntegration_RsyncClientMatching(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	reference := rsyncBinPaths(t)[0]
	scenarios := matchScenarios()
	src := t.TempDir()
	sources := make(map[string][]byte)
	for name, s := range scenarios {
		sources[name] = s[0]
	}
	writeFiles(t, src, sources, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC))
	config := writeDaemonConfig(t, src)

	for _, peer := range rsyncPeers(t) {
		if peer.name == "rsync_2.6.0" {
			continue // predates --inplace
		}
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			for name, s := range scenarios {
				for _, mode := range [][]string{nil, {"--inplace"}} {
					t.Run(name+" "+map[bool]string{false: "rebuilt", true: "in place"}[mode != nil], func(t *testing.T) {
						run := func(pull func(args ...string) (string, error)) (literal, matched int64) {
							dest := t.TempDir()
							writeFiles(t, dest, map[string][]byte{name: s[1]}, time.Unix(1e8, 0))
							// a fixed block size and seed take everything but the matcher out of the comparison
							args := append([]string{"-t", "--no-whole-file", "--stats", "--block-size=700", "--checksum-seed=4242"}, mode...)
							out, err := pull(append(args, moduleURL(name), dest+"/")...)
							if err != nil {
								t.Fatalf("rsync: %v\n%s", err, out)
							}
							if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || !bytes.Equal(got, s[0]) {
								t.Fatalf("reconstructed %d bytes, %v; want %d", len(got), err, len(s[0]))
							}
							return transferStats(t, out)
						}
						wantLiteral, wantMatched := run(func(args ...string) (string, error) {
							return pullFromReference(t, peer, reference, config, args...)
						})
						literal, matched := run(func(args ...string) (string, error) {
							return pullFromServer(t, peer, src, testAuth{}, args...)
						})
						if literal != wantLiteral || matched != wantMatched {
							t.Errorf("literal %d, matched %d; the real daemon sends %d and %d", literal, matched, wantLiteral, wantMatched)
						}
					})
				}
			}
		})
	}
}
