//go:build unix

package rsyncfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// TestIntegration_ClientSpecialFiles lists a real module holding a FIFO, whose file list entry has extra fields below protocol 31.
func TestIntegration_ClientSpecialFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"z-after": []byte("after")}, time.Unix(1e9, 0))
	if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	config := writeDaemonConfig(t, src)
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			sess := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: socketDaemon(t, peer.bin, config)}
			info, err := sess.Lstat("pipe")
			if err != nil || info.Mode().Type() != fs.ModeNamedPipe {
				t.Errorf("Lstat(pipe) = %v, %v", info, err)
			}
			if got, err := fs.ReadFile(sess, "z-after"); err != nil || string(got) != "after" {
				t.Errorf("ReadFile(z-after) = %q, %v", got, err)
			}
		})
	}
}

// TestIntegration_RsyncClientSpecialFiles serves a module holding a FIFO, which is skipped with a note rather than ending the transfer.
func TestIntegration_RsyncClientSpecialFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"a": []byte("a"), "z/last": []byte("z")}, time.Unix(1e9, 0))
	if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			out, err := pullFromServer(t, peer, src, testAuth{}, "-a", moduleURL(""), dest+"/")
			if err != nil || !strings.Contains(out, "pipe") {
				t.Errorf("error %v, want success with a note about the pipe:\n%s", err, out)
			}
			if data, err := os.ReadFile(filepath.Join(dest, "z/last")); err != nil || string(data) != "z" {
				t.Errorf("z/last = %q, %v", data, err)
			}
		})
	}
}
