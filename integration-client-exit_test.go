package rsyncfs

import (
	"errors"
	"io/fs"
	"os/exec"
	"slices"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// TestIntegration_ClientEndsCleanly checks that a real daemon is let finish before a [Client] hangs up, whatever the operation was: it exits with no complaint of its own.  The other tests ignore how the daemon ended, so a mistake in the closing exchange would otherwise go unseen.
func TestIntegration_ClientEndsCleanly(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := clientFixture(t)
	config := writeDaemonConfig(t, src)

	// a name which does not exist is a partial transfer to some releases (exit status 23) and nothing at all to others
	operations := []struct {
		name    string
		run     func(*Client)
		allowed []int
	}{
		{"Stat of a file", func(c *Client) { _, _ = c.Stat("hello.txt") }, nil},
		{"Stat of a directory", func(c *Client) { _, _ = c.Stat("sub") }, nil},
		{"Lstat of a link", func(c *Client) { _, _ = c.Lstat("link") }, nil},
		{"ReadLink", func(c *Client) { _, _ = c.ReadLink("link") }, nil},
		{"ReadDir of the root", func(c *Client) { _, _ = c.ReadDir(".") }, nil},
		{"ReadDir below it", func(c *Client) { _, _ = c.ReadDir("sub/deep") }, nil},
		{"a small file", func(c *Client) { _, _ = fs.ReadFile(c, "hello.txt") }, nil},
		{"a large file", func(c *Client) { _, _ = fs.ReadFile(c, "big") }, nil},
		{"an empty file", func(c *Client) { _, _ = fs.ReadFile(c, "empty") }, nil},
		{"an awkward name", func(c *Client) { _, _ = fs.ReadFile(c, "star*") }, nil},
		{"a file below a directory", func(c *Client) { _, _ = fs.ReadFile(c, "sub/deep/leaf.txt") }, nil},
		{"a missing name", func(c *Client) { _, _ = c.Stat("missing") }, []int{23}},
	}

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			for _, op := range operations {
				t.Run(op.name, func(t *testing.T) {
					dial, daemons := socketDaemonConns(t, peer.bin, config)
					op.run(&Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: dial})
					list := daemons()
					if len(list) == 0 {
						t.Fatal("no daemon was started")
					}
					for _, d := range list {
						_ = d.Close() // reaps it, if the Client has not
						var status *exec.ExitError
						switch {
						case d.exit == nil:
						case errors.As(d.exit, &status):
							if !slices.Contains(op.allowed, status.ExitCode()) {
								t.Errorf("the daemon ended with %v", d.exit)
							}
						default:
							t.Errorf("the daemon ended with %v", d.exit)
						}
					}
				})
			}
		})
	}
}
