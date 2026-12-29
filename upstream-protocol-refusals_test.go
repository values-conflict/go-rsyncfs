package rsyncfs

// Port of the upstream testsuite test protocol/protocol-refusals.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// The upstream test: five forged file list states which a receiving daemon must refuse with a clean protocol error and not a crash or a hang, each named by its case: hardlink-gnum, invalid-root, cleared-index, freed-sublist, and cleared-directory.  Two of them port, and the other three do not (the last paragraph says why).
//
// hardlink-gnum -- what the upstream test catches: with inc_recurse, a non-first hard-link entry carries first_hlink_ndx as its gnum, and a peer can back-reference a gnum that no earlier flist ever declared via XMIT_HLINK_FIRST.  recv_file_entry() only bounds it as [0, ndx_start + used), and the new-node branch in match_gnums() (hlink.c) then hit assert(gnum >= hlink_flist->ndx_start) -- a remotely-reachable abort() of the generator on default (assert-enabled) builds.  The fix replaces the assert with a clean RERR_PROTOCOL; the receiver-side half of the defense is recv_file_entry's bounds check itself ("hard-link reference out of range"), which is the rule this port pins.
//
// hardlink-gnum -- role mapping: upstream pushes a crafted sub-flist at a real daemon receiver; we drive hand-written file list wire bytes at protocol.FlistReader, the recv_file_entry equivalent, with hard-link preservation on (the receiver's -H; without it, the abbreviated form is not interpreted at all -- see the FLAG_HLINKED gate ported in hard-link-flag-bounds).  The reader reads one list, so the attack is made on the first incremental list (ndx_start == 1), where a reference to 0 names an earlier list in which nothing was declared.
//
// hardlink-gnum -- oracle: the crafted entry is refused (a clean error, not a panic, not a silent accept), while the well-formed abbreviated entry that references the declared first-hlink parses cleanly -- proving the reader stayed in sync through the abbreviated form and the bound is the specific thing that fired.  The boundary is pinned on both sides: references to the first of the group parse, and a reference past the end, a negative one, one before the list's start, and one to an entry which leads no group are each refused.
//
// invalid-root -- what the upstream test catches: under inc_recurse, the first file list's parent_ndx defaults to the dir_flist slot 0, and recv_file_list() trusted the peer's "." entry to be the transfer root.  A "." entry with a NON-directory mode never lands in dir_flist, so the slot stays uninitialised and the parent_ndx consumers (generate_files, recv_files, touch_up_dirs) dereference it -- a wild-pointer read on freshly realloc()'d heap.  The fix (upstream flist.c) refuses the entry outright in recv_file_entry: "rejecting non-directory transfer-root entry" (RERR_PROTOCOL).  Three layers stop the bug in wire order; this case gates the attack shape, i.e. that first-layer refusal.
//
// invalid-root -- role mapping: upstream drives a malicious SENDER at the daemon receiver; we drive a malicious DAEMON (hand-written proto-27 wire) at our Client, whose protocol.FlistReader is the recv_file_entry equivalent.  The attack bytes are identical in shape -- a file list whose "." entry carries a regular-file mode -- and the oracle is identical in behavior: the receiver refuses the entry with a clean protocol error instead of indexing a slot that was never filled.  Go makes the C symptom (uninitialised heap deref) unexpressible, but the protocol rule it encodes is the same one we now validate.
//
// invalid-root -- oracle: [Client.Open] on the module root fails with "rejecting non-directory transfer-root entry" (wrapped in "read file list"), no panic; the second entry ("a", a perfectly ordinary file) is never reached, which proves the refusal fired at the "." entry and not at a later stream desync.
//
// Why the other three do not port (cleared-index, freed-sublist, cleared-directory): they are about the lifecycle of a C pool and of inc_recurse sub-flists, and this library has neither.
// - cleared-index: a peer can send duplicate file-list entries; the receiver's flist_sort_and_clean() clear_file()s the second slot (name and mode zeroed) but leaves it indexable, and a transfer-phase ndx for it used to NULL-deref in the name path (the fix refuses it as "refusing transfer of cleared file index N").  The "cleared slot" is a C artifact, and Go's reader builds fresh struct values into a slice with no inactive state: duplicate entries simply parse as two ordinary entries, with no cleared slot for a transfer ndx to target.
// - freed-sublist: in inc_recurse mode the receiver frees each flist as it finishes, and a sub-flist marker sent after the last is freed used to write into the freed pool (a use-after-free; the fix is "refusing sub-flist after final flist was freed").  This library reads a single flat file list and has no sub-flist markers and no freed-pool state, so the window does not exist; the portable residue, a phase rule about when sub-flist markers are legal, belongs to the inc_recurse work.
// - cleared-directory: two top-level directories of the same name both land in dir_flist, the dedup pass clears one, and a sub-flist marker tagged with the cleared dir index used to dereference its NULL name (the fix is "refusing flist for cleared dir_ndx N").  It rides the same inc_recurse machinery (NDX_FLIST_OFFSET markers, per-directory sub-flists, a receiver-maintained dir_flist), which the client never negotiates, so there is no dir slot to clear and no marker to validate.

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// xflagsBytes30 encodes one proto-30 xflags value in the byte/shortint (non-varint) form, mirroring protocol.writeXflags: the extended form (a uint16 with the XMIT_EXTENDED_FLAGS bit in the low byte) whenever any high-bit flag is set, so the first byte is never 0 (which would read as end-of-list).
func xflagsBytes30(xflags int) []byte {
	if xflags&0xFF00 != 0 || xflags == 0 {
		xflags |= protocol.XmitExtendedFlags
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], uint16(xflags))
		return b[:]
	}
	return []byte{byte(xflags)}
}

// hlinkFirstEntry30 encodes a full proto-30 file list entry flagged XMIT_HLINKED and XMIT_HLINK_FIRST (the declared head of a hard-link group; XMIT_HLINK_FIRST alone shares its bit pattern with the I/O error end marker): name, varlong30 size, varlong4 mtime, int32 mode, varint uid, varint gid -- all zero/1000/0644 values, the int32-range form of each.
func hlinkFirstEntry30(name string) []byte {
	var b bytes.Buffer
	b.Write(xflagsBytes30(protocol.XmitHlinked | protocol.XmitHlinkFirst))
	b.WriteByte(byte(len(name)))
	b.WriteString(name)
	var four [4]byte
	binary.LittleEndian.PutUint32(four[:], 0) // size
	b.Write(four[:])
	binary.LittleEndian.PutUint32(four[:], 1000) // mtime
	b.Write(four[:])
	binary.LittleEndian.PutUint32(four[:], 0o100644) // mode
	b.Write(four[:])
	b.WriteByte(0) // uid
	b.WriteByte(0) // gid
	return b.Bytes()
}

// hlinkAbbrevEntry30 encodes an abbreviated proto-30 hard-link entry (XMIT_HLINKED without XMIT_HLINK_FIRST): name + varint first_hlink_ndx and nothing else -- the layout a malicious peer gets to choose the reference of.
func hlinkAbbrevEntry30(name string, ref int32) []byte {
	var b bytes.Buffer
	b.Write(xflagsBytes30(protocol.XmitHlinked))
	b.WriteByte(byte(len(name)))
	b.WriteString(name)
	if err := protocol.WriteVarint(&b, ref); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// TestUpstream_ProtocolRefusals_HardlinkGnum drives the upstream attack shape at the reader: a declared first (ndx 1 -- the first flist's ndx_start), a lawful reference to it, and the crafted reference far past the end of the list.
func TestUpstream_ProtocolRefusals_HardlinkGnum(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(hlinkFirstEntry30("hfirst"))
	buf.Write(hlinkAbbrevEntry30("hgood", 1)) // lawful: references entry ndx 1 ("hfirst")
	buf.Write(hlinkAbbrevEntry30("hbad", 5))  // crafted: past the end (used = 2)
	buf.WriteByte(0)                          // end marker

	r := protocol.NewFlistReader(&buf, 30, false)
	r.SetIncRecurse(true)
	r.SetPreserveHardlinks(true)

	first, err := r.ReadEntry()
	if err != nil || first.Name != "hfirst" {
		t.Fatalf("first entry: %v (%+v)", err, first)
	}
	good, err := r.ReadEntry()
	if err != nil || good.Name != "hgood" || good.HlinkNdx != 1 {
		t.Fatalf("lawful abbreviated entry: %v (%+v)", err, good)
	}
	_, err = r.ReadEntry()
	if err == nil {
		t.Fatal("crafted reference past the end of the list was accepted")
	}
	if !strings.Contains(err.Error(), "hard-link reference out of range") {
		t.Fatalf("ReadEntry error = %q, want the hlink reference bounds refusal", err)
	}
}

// TestUpstream_ProtocolRefusals_HardlinkGnum_Boundary pins the bound itself: references to the first of a group parse, while the other shapes of reference are refused.
func TestUpstream_ProtocolRefusals_HardlinkGnum_Boundary(t *testing.T) {
	build := func(refs ...int32) *bytes.Buffer {
		buf := bytes.NewBuffer(nil)
		buf.Write(hlinkFirstEntry30("base"))
		for i, ref := range refs {
			buf.Write(hlinkAbbrevEntry30(string([]byte{'e', byte('0' + i)}), ref))
		}
		buf.WriteByte(0) // end marker
		return buf
	}

	cases := []struct {
		name string
		refs []int32
		want string
	}{
		{"reference to the declared first (ndx 1) parses", []int32{1}, ""},
		{"second entry also references the first", []int32{1, 1}, ""},
		{"reference to the entry itself (first past the end) is refused", []int32{2}, "hard-link reference out of range"},
		{"reference to an entry which leads no group is refused", []int32{1, 2}, "not the first of a group"},
		{"reference far past the end is refused", []int32{1, 9}, "hard-link reference out of range"},
		{"negative reference is refused", []int32{-1}, "hard-link reference out of range"},
		{"reference before the flist start is refused", []int32{0}, "hard-link gnum 0 precedes flist start 1"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			r := protocol.NewFlistReader(build(tt.refs...), 30, false)
			r.SetIncRecurse(true)
			r.SetPreserveHardlinks(true)
			var last *protocol.FlistEntry
			var err error
			for {
				e, eerr := r.ReadEntry()
				if eerr == io.EOF {
					break
				}
				if eerr != nil {
					err = eerr
					break
				}
				last = e
			}
			if tt.want == "" {
				if err != nil {
					t.Fatalf("ReadEntry: %v (last=%+v)", err, last)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ReadEntry error = %v, want %q", err, tt.want)
			}
		})
	}
}

// runDotFileDaemon is the hand-written malicious daemon for this port: it completes the proto-27 handshake (greeting, module, OK, args, raw seed, filter list) and then streams one MSG_DATA-framed file list in which the transfer root "." is a REGULAR file, followed by an ordinary file "a" -- the exact entry pair from the upstream test (the "a" keeps the list from being diverted to the single-file special case).
func runDotFileDaemon(t *testing.T, conn net.Conn) {
	t.Helper()
	mustWrite := func(b []byte) {
		t.Helper()
		if _, err := conn.Write(b); err != nil {
			t.Errorf("daemon write: %v", err)
		}
	}

	// handshake, mirroring the honest flow (proto 27: no auth, no compat flags, raw seed, raw filter list)
	if g, err := readLine(conn); err != nil || !strings.HasPrefix(g, "@RSYNCD: ") {
		t.Errorf("client greeting: %q (%v)", g, err)
		return
	}
	mustWrite([]byte("@RSYNCD: 27 md4\n"))
	if m, _ := readLine(conn); m != "mod" {
		t.Errorf("module request = %q", m)
		return
	}
	mustWrite([]byte("@RSYNCD: OK\n"))
	for {
		l, err := readLine(conn)
		if err != nil || l == "" {
			break
		}
	}
	mustWrite([]byte{0x2a, 0x00, 0x00, 0x00}) // checksum seed (0x2a, arbitrary non-zero)
	// the filter list: below proto 29 the client sends its one-level listing rule ahead of the terminator
	for {
		var length [4]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			t.Errorf("read filter list: %v", err)
			return
		}
		n := binary.LittleEndian.Uint32(length[:])
		if n == 0 {
			break
		}
		if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
			t.Errorf("read filter rule: %v", err)
			return
		}
	}

	// the file list, one MSG_DATA frame (the daemon's output is multiplexed from proto 23 on)
	//
	// entry 1: "." S_IFREG|0644 -- the transfer root as a regular file
	//   (xflags 0x01 = the TOP_DIR placeholder the pre-28 encoder uses
	//   to avoid a zero flag byte; l2=1; name; longint size; int32
	//   mtime; int32 mode; int32 uid; int32 gid)
	// entry 2: "a" S_IFREG|0644, everything delta-reused (SAME_TIME |
	//   SAME_MODE | SAME_UID | SAME_GID = 0x9A; l2=1; name; longint size)
	// end marker (0x00), then the uid list, gid list, and io_error trailer (all int32 zero for proto < 30)
	payload := []byte{
		0x01, 0x01, 0x2e,
		0x64, 0x00, 0x00, 0x00, // size 100
		0xE8, 0x03, 0x00, 0x00, // mtime 1000
		0xA4, 0x81, 0x00, 0x00, // mode 0o100644
		0, 0, 0, 0, // uid 0
		0, 0, 0, 0, // gid 0
		0x9A, 0x01, 0x61,
		0x64, 0x00, 0x00, 0x00, // size 100
		0x00,       // end marker
		0, 0, 0, 0, // uid list terminator
		0, 0, 0, 0, // gid list terminator
		0, 0, 0, 0, // io_error trailer
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], (7<<24)|uint32(len(payload))) // MPLEX_BASE + MSG_DATA
	mustWrite(hdr[:])
	mustWrite(payload)

	// the client will reject the list and close; drain until then
	_, _ = io.Copy(io.Discard, conn)
}

func TestUpstream_ProtocolRefusals_InvalidRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		daemonConn, clientConn := net.Pipe()
		done := make(chan struct{}, 1)
		go func() {
			defer close(done)
			defer daemonConn.Close()
			runDotFileDaemon(t, daemonConn)
		}()
		defer clientConn.Close()

		c := &Client{Module: "mod", Dial: dialOnce(clientConn)}

		_, err := c.Open(".")
		if err == nil {
			t.Fatal("Open succeeded on a module whose transfer root is a regular file")
		}
		if !strings.Contains(err.Error(), "rejecting non-directory transfer-root entry") {
			t.Fatalf("Open error = %q, want the transfer-root refusal", err)
		}
		<-done
	})
}
