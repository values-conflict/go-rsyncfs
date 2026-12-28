package rsyncfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// hangupConn records whether its user heard the other end hang up (an EOF) before it closed the connection itself.
type hangupConn struct {
	io.ReadWriteCloser
	heard bool
}

func (c *hangupConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if err == io.EOF {
		c.heard = true
	}
	return n, err
}

// TestClientLetsTheDaemonEndAfterAnEmptyList pins that a [Client] which asked for a name the daemon does not have listens until the daemon hangs up, at each protocol version.  A daemon which has nothing to send ends by itself, and what it still has to say (a release as old as 2.6.0 ends by complaining of the I/O error) is lost on a peer which has already gone, which turns its exit status into a stream error.  Which of the real daemons does that depends on the race between the two ends, so it is only caught reliably here.
func TestClientLetsTheDaemonEndAfterAnEmptyList(t *testing.T) {
	for version := protocol.MinProtocolVersion; version <= protocol.CurrentProtocolVersion; version++ {
		t.Run(fmt.Sprintf("proto=%d", version), func(t *testing.T) {
			t.Parallel()
			server, err := NewServer(&ServerModule{Name: "m", FS: fstest.MapFS{"f": {Data: []byte("hello")}}})
			if err != nil {
				t.Fatal(err)
			}
			dial, _ := dialServer(t, server)
			var conns []*hangupConn
			c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: func(module string) (io.ReadWriteCloser, error) {
				conn, err := dial(module)
				if err != nil {
					return nil, err
				}
				h := &hangupConn{ReadWriteCloser: conn}
				conns = append(conns, h)
				return h, nil
			}}

			if _, err := c.Stat("missing"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Stat of a missing name: %v, want %v", err, fs.ErrNotExist)
			}
			if len(conns) != 1 {
				t.Fatalf("%d connections, want 1", len(conns))
			}
			if !conns[0].heard {
				t.Error("the Client closed the connection before the daemon hung up")
			}
		})
	}
}
