package rsyncfs

import (
	"fmt"
	"io"
	"io/fs"
	"testing"
	"testing/fstest"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// flightConn counts how many times its user starts writing after having read, or before doing anything: each is a point where the other end has to answer before the user can go on, so it is a round trip on a slow link.
type flightConn struct {
	io.ReadWriteCloser
	flights *int
	reading bool
	started bool
}

func (c *flightConn) Write(p []byte) (int, error) {
	if c.reading || !c.started {
		*c.flights++
	}
	c.reading, c.started = false, true
	return c.ReadWriteCloser.Write(p)
}

func (c *flightConn) Read(p []byte) (int, error) {
	c.reading = true
	return c.ReadWriteCloser.Read(p)
}

// TestClientRoundTrips pins how many times a [Client] waits for its daemon in an operation, at each protocol version.  The handshake is most of what a small operation costs on a slow link, so a mistake which adds a wait (writing the closing NDX_DONEs one at a time, say) shows here and nowhere else.
func TestClientRoundTrips(t *testing.T) {
	for _, auth := range []bool{false, true} {
		for version := protocol.MinProtocolVersion; version <= protocol.CurrentProtocolVersion; version++ {
			for _, op := range []string{"Stat", "ReadDir", "ReadFile"} {
				t.Run(fmt.Sprintf("auth=%t/proto=%d/%s", auth, version, op), func(t *testing.T) {
					t.Parallel()
					synctest.Test(t, func(t *testing.T) {
						mod := &ServerModule{Name: "m", FS: fstest.MapFS{"d/f": {Data: []byte("hello")}}}
						c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}}
						if auth {
							mod.AuthCallback = func(user, digest, challenge string) ([]byte, error) {
								return PasswordAuth("pw")(digest, challenge)
							}
							c.AuthUser, c.AuthResponse = "u", PasswordAuth("pw")
						}
						server, err := NewServer(mod)
						if err != nil {
							t.Fatal(err)
						}
						dial, _ := dialServer(t, server)
						flights := 0
						c.Dial = func(module string) (io.ReadWriteCloser, error) {
							conn, err := dial(module)
							return &flightConn{ReadWriteCloser: conn, flights: &flights}, err
						}
						switch op {
						case "Stat":
							_, err = c.Stat("d/f")
						case "ReadDir":
							_, err = c.ReadDir("d")
						case "ReadFile":
							_, err = fs.ReadFile(c, "d/f")
						}
						if err != nil {
							t.Fatal(err)
						}

						// five up to protocol 29, one more from 30, and from 31 the echo of the final goodbye which is answered with a write that nothing waits for; authenticating and asking for data are one each
						want := 5
						if version >= 30 {
							want++
						}
						if version >= 31 {
							want++
						}
						if auth {
							want++
						}
						if op == "ReadFile" {
							want++
						}
						if flights != want {
							t.Errorf("%d flights, want %d", flights, want)
						}
					})
				})
			}
		}
	}
}
