package rsyncfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// TestIntegration_ClientDaemonMessages checks that our Client copes with what a real daemon interleaves with the data: its configured timeout, and its complaints about things it cannot read.
func TestIntegration_ClientDaemonMessages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}

	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{
		"hello":        []byte("hello"),
		"locked/inner": []byte("inner"),
		"noperm":       []byte("secret"),
	}, time.Unix(1e9, 0))
	for _, name := range []string{"locked", "noperm"} {
		p := filepath.Join(src, name)
		if err := os.Chmod(p, 0); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
	}
	config := writeDaemonConfig(t, src, "timeout = 600")

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			session := func(t *testing.T) *Client {
				t.Helper()
				return &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: socketDaemon(t, peer.bin, config)}
			}

			t.Run("timeout", func(t *testing.T) {
				if got, err := fs.ReadFile(session(t), "hello"); err != nil || string(got) != "hello" {
					t.Errorf("ReadFile = %q, %v", got, err)
				}
			})

			t.Run("unreadable directory", func(t *testing.T) {
				c := session(t)
				// only the listing which meets the trouble is affected, except below protocol 29, whose daemons read each immediate subdirectory to list a directory
				version := peer.protocol
				if version == 0 {
					version, _ = daemonProtoVersionFor(t, peer.bin)
				}
				entries, err := c.ReadDir(".")
				if version < firstDirsVersion && errors.Is(err, ErrIncompleteList) {
					err = nil
				}
				if err != nil || !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == "locked" }) {
					t.Errorf("ReadDir(.) = %v, %v; want a clean listing", entries, err)
				}
				if entries, err := c.ReadDir("locked"); !errors.Is(err, ErrIncompleteList) {
					t.Errorf("ReadDir(locked) = %v, %v; want ErrIncompleteList", entries, err)
				}
				if _, err := fs.ReadFile(c, "locked/inner"); !errors.Is(err, fs.ErrNotExist) || !errors.Is(err, ErrIncompleteList) {
					t.Errorf("ReadFile under the locked directory = %v, want both ErrNotExist and ErrIncompleteList", err)
				}
			})

			t.Run("unreadable file", func(t *testing.T) {
				_, err := fs.ReadFile(session(t), "noperm")
				if err == nil || !strings.Contains(err.Error(), "Permission denied") {
					t.Errorf("ReadFile = %v, want the daemon's reason", err)
				}
			})
		})
	}
}
