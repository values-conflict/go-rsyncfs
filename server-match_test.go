package rsyncfs

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// legacyPull is a hand-written generator which has driven our Server to the start of its selector loop at a protocol below 30, where everything the client sends is unmultiplexed.
type legacyPull struct {
	conn    io.ReadWriteCloser
	version int
	in      *flushedMux
	done    chan error
}

func startLegacyPull(t *testing.T, version int, files fstest.MapFS) *legacyPull {
	t.Helper()
	s, err := NewServer(&ServerModule{Name: testModule, FS: files})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server, client := BufPipe()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- s.HandleConnection(server)
	}()
	// a framing disagreement leaves both sides waiting on each other, so hang up rather than hang
	watchdog := time.AfterFunc(10*time.Second, func() { _ = client.Close() })
	t.Cleanup(func() {
		watchdog.Stop()
		_ = client.Close()
	})

	c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: version}, Dial: dialOnce(client)}
	root := query{path: ".", contents: true}
	sess, err := c.connect(root)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, _, err := sess.readList(root); err != nil {
		t.Fatalf("read file list: %v", err)
	}
	return &legacyPull{conn: client, version: version, in: &flushedMux{sess.in}, done: done}
}

// flushedMux is the demultiplexed data channel of a [legacyPull].
type flushedMux struct{ io.Reader }

// serverError waits for the server to give up on the connection.
func (p *legacyPull) serverError(t *testing.T) error {
	t.Helper()
	go func() { _, _ = io.Copy(io.Discard, p.conn) }()
	select {
	case err := <-p.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("server did not give up on the connection")
		return nil
	}
}

func TestServerRejectsAbsurdSumCount(t *testing.T) {
	p := startLegacyPull(t, 29, fstest.MapFS{"a": {Data: []byte("0123456789")}})
	// the "." directory sorts first, so ndx 1 is the file
	if err := protocol.WriteSelector(p.conn, &protocol.NdxState{}, p.version, &protocol.Selector{Ndx: 1, Iflags: protocol.ItemTransfer}); err != nil {
		t.Fatalf("write selector: %v", err)
	}
	if err := protocol.WriteSumHead(p.conn, protocol.SumHead{Count: 1<<31 - 1, BLength: 1, S2Length: 16}, p.version); err != nil {
		t.Fatalf("write sum head: %v", err)
	}
	if err := p.serverError(t); err == nil || !strings.Contains(err.Error(), "checksum count") {
		t.Errorf("server returned %v, want a checksum count error", err)
	}
}

// TestServerLegacyStrongSumLength checks that below protocol 27, where the strong sum length is not on the wire, it is 2 bytes the first time a file is sent and 16 when the generator asks for it again after a failed verification (upstream csum_length and FLAG_FILE_SENT).
func TestServerLegacyStrongSumLength(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefgh"), 256)
	p := startLegacyPull(t, 26, fstest.MapFS{"a": {Data: data}})
	const blockLength = 700
	ndx := &protocol.NdxState{}

	for attempt, sumLength := range []int{2, 16} {
		if err := protocol.WriteSelector(p.conn, ndx, p.version, &protocol.Selector{Ndx: 1}); err != nil {
			t.Fatalf("write selector: %v", err)
		}
		head := protocol.SumHead{Count: 3, BLength: blockLength, Remainder: int32(len(data) % blockLength)}
		if err := protocol.WriteSumHead(p.conn, head, p.version); err != nil {
			t.Fatalf("write sum head: %v", err)
		}
		var sums bytes.Buffer
		for off := 0; off < len(data); off += blockLength {
			block := data[off:min(off+blockLength, len(data))]
			_ = protocol.WriteInt32(&sums, int32(protocol.Checksum1(block)))
			// the seed does not matter to the framing under test, so no block needs to match
			sums.Write(make([]byte, sumLength))
		}
		if _, err := p.conn.Write(sums.Bytes()); err != nil {
			t.Fatalf("write sums: %v", err)
		}

		if _, err := protocol.ReadSelector(p.in, &protocol.NdxState{}, p.version); err != nil {
			t.Fatalf("attempt %d: read echoed selector: %v", attempt, err)
		}
		if _, err := protocol.ReadSumHead(p.in, p.version); err != nil {
			t.Fatalf("attempt %d: read echoed sum head: %v", attempt, err)
		}
		delta := protocol.NewDeltaReader(p.in)
		for {
			_, _, isEnd, err := delta.ReadToken()
			if err != nil {
				t.Fatalf("attempt %d: read delta: %v", attempt, err)
			}
			if isEnd {
				break
			}
		}
		if _, err := io.ReadFull(p.in, make([]byte, 16)); err != nil {
			t.Fatalf("attempt %d: read file sum: %v", attempt, err)
		}
	}
}

// TestServerInPlaceDropsBypassedBlocks checks that blocks which a client rebuilding in place has already overwritten leave the search.  Merely skipping them at every offset would let a crafted basis make the search quadratic again, past the chain cap (upstream unlinks bypassed entries).
func TestServerInPlaceDropsBypassedBlocks(t *testing.T) {
	const blocks = 20000
	src := bytes.Repeat([]byte{collisionFill}, blocks*collisionBlockLen+2<<20)
	rebuilt, fileSum, seed, _ := runHashsearchCollisionTransfer(t, src, false, blocks, "--inplace")
	if !bytes.Equal(rebuilt, src) {
		t.Fatalf("delta reconstructed %d bytes, want %d", len(rebuilt), len(src))
	}
	if want := protocol.FileChecksum(src, "md4", 27, seed); !bytes.Equal(fileSum, want) {
		t.Fatalf("whole-file checksum = %x, want %x", fileSum, want)
	}
}
