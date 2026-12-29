package rsyncfs

// Port of the upstream testsuite test protocol/unsupported-file-types.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1252
//
// What the upstream test catches: recv_file_entry() refuses a file list entry whose mode has a file type which is none of the seven there are ("invalid file mode"), and that check once took in the two which only some systems have: a Solaris door (0150000), and an event port (0160000, a value which a BSD's whiteout has as well).  A sender on such a system which met one in a directory ended the whole transfer for its receiver.  The fix lets both through the check, and the generator skips them ("skipping non-regular file"), so that nothing is created for them and the entries around them are carried out.  The test is a malicious sender, a hand-written flat file list of two entries with those modes and a directory called last after them, and it asks of the receiving daemon that the directory was made, that nothing else was, and that its log does not say "invalid file mode"; it then sends the type 0030000, which is no type at all, and asks that it still be refused.
//
// Our implementation: protocol.FlistReader takes both types (readEntryBody in protocol/flist-reader.go) and reads them as any entry which has nothing more than the usual fields: neither carries device numbers or a link target, which only a device, a link, and (below protocol 31) a FIFO or a socket do.  A Client has nothing to create, and shows the pair as [fs.ModeIrregular], which is what io/fs has for a type which it has no name for, so that a listing holds them and a read of one says that it is not a regular file.  Every other type bit pattern is still an "invalid file mode".
//
// Oracle: a file list with both types between a regular file and a directory called last reads back whole in every protocol, each entry with the mode it was sent with and the list ending where it should, which it could not do if either entry had been read with too many or too few fields.  Every value of the type bits which names no type (and not only the 0030000 of the upstream test) is refused, so that the exception is no wider than the two values.  A hand-written protocol 27 daemon, whose bytes do not come from our writer, lists a regular file, a door, an event port, and a directory for a Client: all four are listed, the two which io/fs has no type for as [fs.ModeIrregular] and the neighbours with the types and sizes they have, and a read of the door ends in an error and not in a hang.  The same daemon sending the type 0030000 is refused as an invalid file mode.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestUpstream_UnsupportedFileTypes(t *testing.T) {
	t.Parallel()
	for _, version := range []int{27, 29, 30, 31, 33} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			varint := version >= 30
			// the second door has the mode of the one before it, which a writer leaves out
			entries := []*protocol.FlistEntry{
				{Name: "before", Mode: 0o100644, Mtime: 1e9, Size: 1},
				{Name: "door0", Mode: 0o150600, Mtime: 1e9},
				{Name: "door1", Mode: 0o150600, Mtime: 1e9},
				{Name: "port", Mode: 0o160600, Mtime: 1e9},
				{Name: "last", Mode: 0o040755, Mtime: 1e9},
			}
			var wire bytes.Buffer
			w := protocol.NewFlistWriter(&wire, version, varint)
			for _, e := range entries {
				if err := w.WriteEntry(e); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.WriteEndMarker(0); err != nil {
				t.Fatal(err)
			}

			r := protocol.NewFlistReader(&wire, version, varint)
			for i, want := range entries {
				e, err := r.ReadEntry()
				if err != nil || e.Name != want.Name || e.Mode != want.Mode {
					t.Fatalf("entry %d = %+v, %v; want %q with mode %#o", i, e, err, want.Name, want.Mode)
				}
			}
			if _, err := r.ReadEntry(); !errors.Is(err, io.EOF) {
				t.Errorf("after the entries: %v, want the end of the list", err)
			}
		})
	}

	// every value of the type bits which is none of the nine there are: no type at all, and the six which name nothing, the last of them with all four bits set
	for _, mode := range []uint32{0o000600, 0o030600, 0o050600, 0o070600, 0o110600, 0o130600, 0o170600} {
		t.Run(fmt.Sprintf("refuses the type %#o", mode&0o170000), func(t *testing.T) {
			t.Parallel()
			for _, version := range []int{27, 31} {
				var wire bytes.Buffer
				w := protocol.NewFlistWriter(&wire, version, version >= 30)
				for _, e := range []*protocol.FlistEntry{
					{Name: "before", Mode: 0o100644, Mtime: 1e9, Size: 1},
					{Name: "bad", Mode: mode, Mtime: 1e9},
				} {
					if err := w.WriteEntry(e); err != nil {
						t.Fatal(err)
					}
				}
				r := protocol.NewFlistReader(&wire, version, version >= 30)
				if e, err := r.ReadEntry(); err != nil || e.Name != "before" {
					t.Fatalf("protocol %d, the entry before: %+v, %v", version, e, err)
				}
				if _, err := r.ReadEntry(); err == nil || !strings.Contains(err.Error(), "invalid file mode") {
					t.Errorf("protocol %d, the mode %#o: %v, want it refused as an invalid file mode", version, mode, err)
				}
			}
		})
	}
}

// listedEntry is one entry of the list which [runTypesDaemon] sends.
type listedEntry struct {
	name string
	mode uint32
	size uint32
}

// typesEntry27 is the protocol 27 encoding of one file list entry with no flag but the one which keeps the first byte from being zero: the length of the name and the name, the size, modification time, mode, uid, and gid in four bytes each, and for a regular file the device and inode numbers which the Client's -H makes a daemon send.  Nothing in it is shared with the entry before, and a door or an event port has nothing more than the rest, which is how upstream's recv_file_entry reads them.
func typesEntry27(e listedEntry) []byte {
	b := []byte{0x01, byte(len(e.name))}
	b = append(b, e.name...)
	for _, v := range []uint32{e.size, 1000, e.mode, 0, 0} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	if e.mode&0o170000 == 0o100000 {
		b = binary.LittleEndian.AppendUint32(b, 7) // device
		b = binary.LittleEndian.AppendUint32(b, 8) // inode
	}
	return b
}

// typesFrame is b as one MSG_DATA frame, the way a daemon's output is sent from protocol 23.
func typesFrame(b []byte) []byte {
	return append(binary.LittleEndian.AppendUint32(nil, 7<<24|uint32(len(b))), b...)
}

// runTypesDaemon is the hand-written daemon for this port, one connection of it.  It makes the protocol 27 handshake, and answers the request which follows with a list of the entries it is given, for the directory (when asked for the module's contents) or for the one name it was asked for, and then goes through the end of the session which a Client makes after a list: three NDX_DONE from the Client, and two echoed, with the three counts of statistics.
func runTypesDaemon(t *testing.T, conn net.Conn, entries []listedEntry) {
	t.Helper()
	if g, err := readLine(conn); err != nil || !strings.HasPrefix(g, "@RSYNCD: ") {
		t.Errorf("client greeting: %q, %v", g, err)
		return
	}
	if _, err := conn.Write([]byte("@RSYNCD: 27 md4\n")); err != nil {
		return
	}
	if m, _ := readLine(conn); m != "mod" {
		t.Errorf("module request = %q", m)
		return
	}
	if _, err := conn.Write([]byte("@RSYNCD: OK\n")); err != nil {
		return
	}
	var args []string
	for {
		l, err := readLine(conn)
		if err != nil {
			t.Errorf("read arguments: %v", err)
			return
		}
		if l == "" {
			break
		}
		args = append(args, l)
	}
	if _, err := conn.Write([]byte{0x2a, 0, 0, 0}); err != nil { // the checksum seed
		return
	}
	// the filter list, which holds the rule that asks for a single level below protocol 29
	for {
		var length [4]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return
		}
		n := binary.LittleEndian.Uint32(length[:])
		if n == 0 {
			break
		}
		if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
			return
		}
	}

	// the last argument is the module and the path which was asked for, with a slash after it for a directory's contents
	asked := strings.TrimPrefix(args[len(args)-1], "mod/")
	var list []byte
	if asked == "" {
		list = typesEntry27(listedEntry{name: ".", mode: 0o040755})
		for _, e := range entries {
			list = append(list, typesEntry27(e)...)
		}
	} else if i := slices.IndexFunc(entries, func(e listedEntry) bool { return e.name == asked }); i >= 0 {
		list = typesEntry27(entries[i])
	}
	list = append(list, 0)                    // the end of the list
	list = append(list, make([]byte, 3*4)...) // the uid and gid lists, and the I/O error trailer
	if _, err := conn.Write(typesFrame(list)); err != nil {
		return // the Client has refused the list and hung up
	}
	var done [3 * 4]byte
	if _, err := io.ReadFull(conn, done[:]); err != nil {
		return
	}
	var goodbye []byte
	for range 2 {
		goodbye = binary.LittleEndian.AppendUint32(goodbye, 0xffffffff) // NDX_DONE
	}
	goodbye = append(goodbye, make([]byte, 3*4)...) // the statistics
	if _, err := conn.Write(typesFrame(goodbye)); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// typesClient is a Client of a module which holds entries, each connection of which is made to a [runTypesDaemon] of its own.
func typesClient(t *testing.T, entries []listedEntry) *Client {
	t.Helper()
	return &Client{Module: "mod", Dial: func(string) (io.ReadWriteCloser, error) {
		daemon, client := net.Pipe()
		go func() {
			defer daemon.Close()
			runTypesDaemon(t, daemon, entries)
		}()
		t.Cleanup(func() { _ = client.Close() })
		return client, nil
	}}
}

func TestUpstream_UnsupportedFileTypes_Client(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := typesClient(t, []listedEntry{
			{name: "before", mode: 0o100644, size: 6},
			{name: "door", mode: 0o150600},
			{name: "port", mode: 0o160600},
			{name: "last", mode: 0o040755},
		})

		entries, err := c.ReadDir(".")
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		// a listing is sorted by name, whatever the order the daemon sent
		want := []struct {
			name string
			typ  fs.FileMode
			perm fs.FileMode
		}{
			{"before", 0, 0o644},
			{"door", fs.ModeIrregular, 0o600},
			{"last", fs.ModeDir, 0o755},
			{"port", fs.ModeIrregular, 0o600},
		}
		if len(entries) != len(want) {
			t.Fatalf("ReadDir returned %d entries, want %d: %v", len(entries), len(want), entries)
		}
		for i, w := range want {
			info, err := entries[i].Info()
			if err != nil {
				t.Fatal(err)
			}
			if entries[i].Name() != w.name || entries[i].Type() != w.typ || info.Mode() != w.typ|w.perm {
				t.Errorf("entry %d = %q, type %v, mode %v; want %q, type %v, mode %v", i, entries[i].Name(), entries[i].Type(), info.Mode(), w.name, w.typ, w.typ|w.perm)
			}
		}
		if info, _ := entries[0].Info(); info.Size() != 6 {
			t.Errorf("the file before them has size %d, want 6", info.Size())
		}

		info, err := fs.Stat(c, "door")
		if err != nil || info.Mode().Type() != fs.ModeIrregular || info.Mode().IsRegular() {
			t.Errorf("Stat of the door = %v, %v; want an irregular file", info, err)
		}

		// there is nothing to read in a door
		if data, err := fs.ReadFile(c, "door"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("ReadFile of the door = %q, %v; want an error saying it is not a regular file", data, err)
		}
	})
}

func TestUpstream_UnsupportedFileTypes_ClientRefusesUnknownType(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := typesClient(t, []listedEntry{
			{name: "before", mode: 0o100644, size: 6},
			{name: "bad", mode: 0o030600},
			{name: "last", mode: 0o040755},
		})
		if entries, err := c.ReadDir("."); err == nil || !strings.Contains(err.Error(), "invalid file mode") {
			t.Errorf("ReadDir = %v, %v; want the type 0030000 refused as an invalid file mode", entries, err)
		}
	})
}
