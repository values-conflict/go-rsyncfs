package rsyncfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestIntegration_RsyncClientDelta pulls binary files from our Server with every real client and protocol version, first into an empty directory and then over existing copies, checking content and how much of it travelled as block matches.
func TestIntegration_RsyncClientDelta(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}

	files := boundaryFiles()
	var total int64
	for _, data := range files {
		total += int64(len(data))
	}
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			src := t.TempDir()
			writeFiles(t, src, files, old.Add(time.Hour))

			check := func(t *testing.T, dest string) {
				t.Helper()
				for name, want := range files {
					got, err := os.ReadFile(filepath.Join(dest, name))
					if err != nil {
						t.Errorf("read %s: %v", name, err)
					} else if !bytes.Equal(got, want) {
						t.Errorf("%s: got %d bytes which differ from the %d byte source", name, len(got), len(want))
					}
				}
			}
			pull := func(t *testing.T, dest string) (literal, matched int64) {
				t.Helper()
				out, err := pullFromServer(t, peer, src, testAuth{}, "-av", "--no-whole-file", "--stats", moduleURL(""), dest+"/")
				if err != nil {
					t.Fatalf("rsync: %v\n%s", err, out)
				}
				check(t, dest)
				literal, matched = transferStats(t, out)
				// what the client says it received is what our daemon reports having written: the literal data plus a modest amount of protocol
				if received := bytesReceived(t, out); received < literal || received > literal+4096 {
					t.Errorf("client reports %d bytes received for %d literal bytes", received, literal)
				}
				return literal, matched
			}

			t.Run("fresh", func(t *testing.T) {
				literal, matched := pull(t, t.TempDir())
				if literal != total || matched != 0 {
					t.Errorf("literal %d, matched %d; want %d, 0", literal, matched, total)
				}
			})

			t.Run("identical basis", func(t *testing.T) {
				dest := t.TempDir()
				writeFiles(t, dest, files, old)
				literal, matched := pull(t, dest)
				if literal != 0 || matched != total {
					t.Errorf("literal %d, matched %d; want 0, %d", literal, matched, total)
				}
			})

			t.Run("edited basis", func(t *testing.T) {
				basis := make(map[string][]byte, len(files))
				for name, data := range files {
					basis[name] = data
				}
				big := files["f262144"]
				basis["f262144"] = append(append(append([]byte(nil), big[:100000]...), "an insertion which shifts every later block"...), big[100000:]...)
				dest := t.TempDir()
				writeFiles(t, dest, basis, old)
				literal, matched := pull(t, dest)
				if literal+matched != total || literal > 4096 {
					t.Errorf("literal %d, matched %d; want a sum of %d with at most 4096 literal", literal, matched, total)
				}
			})
		})
	}
}
