package rsyncfs

// Port of the upstream testsuite test daemon-argv-limit_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: a daemon reads the client's arguments, up to the empty one which ends them, into an array of a fixed size.  A client which sent seventeen thousand of them, which no honest one has reason to, once ran the daemon past the end of it.  The test is a raw client which does that and looks to see that the daemon is still there to be talked to.
//
// Our implementation: protocol.ReadArgs counts the arguments as they arrive and refuses the one after its limit of 16000 with "too many arguments" (upstream MAX_DAEMON_ARGS), and every one is bounded in length as well (readDelimitedArgs in protocol/args.go).  Nothing is sized by what the client says to expect, since it says nothing.
//
// Oracle: the same client, at protocol 31, sends seventeen thousand arguments after the module name.  HandleConnection returns an error which says too many, does not panic, and the Server then answers a listing on a new connection as if nothing had happened.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
)

func TestUpstream_DaemonArgvLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := NewServer(&ServerModule{Name: "mod", FS: fstest.MapFS{"f": {Data: []byte("data\n")}}})
		if err != nil {
			t.Fatal(err)
		}

		serverConn, clientConn := net.Pipe()
		done := serve(t, s, serverConn, clientConn)
		if g, err := readLine(clientConn); err != nil || !strings.HasPrefix(g, "@RSYNCD: ") {
			t.Fatalf("greeting %q, %v", g, err)
		}
		clientConn.Write([]byte("@RSYNCD: 31.0\nmod\n"))
		if l, err := readLine(clientConn); err != nil || l != "@RSYNCD: OK" {
			t.Fatalf("answer to the module name: %q, %v", l, err)
		}
		var args bytes.Buffer
		for i := range 17000 {
			fmt.Fprintf(&args, "a%05d\x00", i)
		}
		args.WriteByte(0)
		// the server stops reading and hangs up, which ends this write
		_, _ = clientConn.Write(args.Bytes())
		if err := serverResult(t, done); err == nil || !strings.Contains(err.Error(), "too many arguments") {
			t.Fatalf("HandleConnection = %v, want a refusal of so many arguments", err)
		}

		// the server is still there
		serverConn, clientConn = net.Pipe()
		done = serve(t, s, serverConn, clientConn)
		if _, err := readLine(clientConn); err != nil {
			t.Fatal(err)
		}
		clientConn.Write([]byte("@RSYNCD: 31.0\n#list\n"))
		var listing bytes.Buffer
		_, _ = io.Copy(&listing, clientConn)
		if !strings.Contains(listing.String(), "mod") {
			t.Errorf("listing after the refusal = %q", listing.String())
		}
		if err := serverResult(t, done); err != nil {
			t.Errorf("the listing: %v", err)
		}
	})
}
