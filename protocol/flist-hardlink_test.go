package protocol_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// hlinkWire assembles a protocol 30 file list in the non-varint flag form.
type hlinkWire struct {
	t *testing.T
	bytes.Buffer
}

func (w *hlinkWire) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

// name writes the flags and name which start every entry.
func (w *hlinkWire) name(xflags int, name string) {
	w.t.Helper()
	w.must(protocol.WriteUint16(w, uint16(xflags|protocol.XmitExtendedFlags)))
	w.WriteByte(byte(len(name)))
	w.WriteString(name)
}

// stat writes whichever of size, mtime, mode, uid, and gid the flags call for.
func (w *hlinkWire) stat(xflags int, size, mtime int64, mode uint32, uid, gid int32) {
	w.t.Helper()
	w.must(protocol.WriteVarlong(w, size, 3))
	if xflags&protocol.XmitSameTime == 0 {
		w.must(protocol.WriteVarlong(w, mtime, 4))
	}
	if xflags&protocol.XmitSameMode == 0 {
		w.must(protocol.WriteUint32(w, mode))
	}
	if xflags&protocol.XmitSameUID == 0 {
		w.must(protocol.WriteVarint(w, uid))
	}
	if xflags&protocol.XmitSameGID == 0 {
		w.must(protocol.WriteVarint(w, gid))
	}
}

// abbrev writes an entry which refers back to the first of its hard link group.
func (w *hlinkWire) abbrev(name string, ref int32) {
	w.t.Helper()
	w.name(protocol.XmitHlinked, name)
	w.must(protocol.WriteVarint(w, ref))
}

func readAll(r *protocol.FlistReader) (entries []*protocol.FlistEntry, err error) {
	for {
		e, err := r.ReadEntry()
		if err == io.EOF {
			return entries, nil
		}
		if err != nil {
			return entries, err
		}
		entries = append(entries, e)
	}
}

const (
	head     = protocol.XmitHlinked | protocol.XmitHlinkFirst
	sameStat = protocol.XmitSameTime | protocol.XmitSameMode | protocol.XmitSameUID | protocol.XmitSameGID
)

// TestFlistHardlinkAbbreviated checks that an abbreviated entry, which carries only a name and a reference, takes everything else from the referenced entry, including as far as the following entries' "same as before" flags are concerned.
func TestFlistHardlinkAbbreviated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		inc   bool
		start int32
	}{
		{"flat list", false, 0},
		{"first incremental list", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &hlinkWire{t: t}
			sum := bytes.Repeat([]byte{0xab}, 16)
			w.name(head, "a")
			w.stat(head, 5, 1000, 0o100640, 7, 8)
			w.Write(sum)
			w.name(0, "x")
			w.stat(0, 6, 2000, 0o100600, 1, 2)
			w.Write(make([]byte, 16))
			w.abbrev("b", tc.start)
			w.name(sameStat, "c")
			w.stat(sameStat, 9, 0, 0, 0, 0)
			w.Write(make([]byte, 16))
			w.WriteByte(0)

			r := protocol.NewFlistReader(w, 30, false)
			r.SetIncRecurse(tc.inc)
			r.SetAlwaysChecksum(true)
			got, err := readAll(r)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(got) != 4 {
				t.Fatalf("read %d entries, want 4", len(got))
			}
			a, x, b, c := got[0], got[1], got[2], got[3]
			if !a.Hlinked || a.HlinkNdx != tc.start {
				t.Errorf("first of the group: Hlinked %v, HlinkNdx %d; want true, %d", a.Hlinked, a.HlinkNdx, tc.start)
			}
			if x.Hlinked {
				t.Errorf("unlinked entry is marked Hlinked")
			}
			if b.Name != "b" || !b.Hlinked || b.HlinkNdx != tc.start || b.Size != 5 || b.Mtime != 1000 || b.Mode != 0o100640 || b.UID != 7 || b.GID != 8 || !bytes.Equal(b.Checksum, sum) {
				t.Errorf("abbreviated entry = %+v, want the first entry's metadata", b)
			}
			if c.Hlinked || c.Size != 9 || c.Mtime != 1000 || c.Mode != 0o100640 || c.UID != 7 || c.GID != 8 {
				t.Errorf("entry after the abbreviated one = %+v, want it to inherit the abbreviated entry's metadata", c)
			}
		})
	}
}

// TestFlistHardlinkAbbreviatedKinds checks that a symbolic link's target and a device's numbers come along too.
func TestFlistHardlinkAbbreviatedKinds(t *testing.T) {
	w := &hlinkWire{t: t}
	w.name(head, "link")
	w.stat(head, 6, 1000, 0o120777, 0, 0)
	w.must(protocol.WriteVarint(w, 6))
	w.WriteString("target")
	w.abbrev("link2", 0)
	w.name(head, "dev")
	w.stat(head, 0, 1000, 0o020600, 0, 0)
	w.must(protocol.WriteVarint(w, 8)) // major
	w.must(protocol.WriteVarint(w, 3)) // minor
	w.name(0, "otherdev")
	w.stat(0, 0, 1000, 0o020600, 0, 0)
	w.must(protocol.WriteVarint(w, 9))
	w.must(protocol.WriteVarint(w, 1))
	w.abbrev("dev2", 2)
	w.name(protocol.XmitSameRdevMajor, "dev3")
	w.stat(protocol.XmitSameRdevMajor, 0, 1000, 0o020600, 0, 0)
	w.must(protocol.WriteVarint(w, 4))
	w.WriteByte(0)

	got, err := readAll(protocol.NewFlistReader(w, 30, false))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got[1].LinkTarget != "target" || got[1].Mode != 0o120777 {
		t.Errorf("abbreviated symlink = %+v", got[1])
	}
	if got[4].RdevMajor != 8 || got[4].RdevMinor != 3 {
		t.Errorf("abbreviated device = %d,%d, want 8,3", got[4].RdevMajor, got[4].RdevMinor)
	}
	if got[5].RdevMajor != 8 || got[5].RdevMinor != 4 {
		t.Errorf("device after the abbreviated one = %d,%d, want 8,4", got[5].RdevMajor, got[5].RdevMinor)
	}
}

func TestFlistHardlinkBadReference(t *testing.T) {
	for _, tc := range []struct {
		name string
		inc  bool
		ref  int32
		want string
	}{
		{"negative", false, -1, "out of range"},
		{"itself", false, 2, "out of range"},
		{"not the first of a group", false, 1, "not the first of a group"},
		{"before the first incremental list", true, 0, "precedes flist start 1"},
		{"itself in an incremental list", true, 3, "out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &hlinkWire{t: t}
			w.name(head, "a")
			w.stat(head, 0, 1000, 0o100644, 0, 0)
			w.name(0, "plain")
			w.stat(0, 0, 1000, 0o100644, 0, 0)
			w.abbrev("bad", tc.ref)
			w.WriteByte(0)

			r := protocol.NewFlistReader(w, 30, false)
			r.SetIncRecurse(tc.inc)
			if _, err := readAll(r); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("read error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestFlistHardlinkAbbreviatedRoot checks that the transfer root cannot be smuggled in as a file by way of a reference.
func TestFlistHardlinkAbbreviatedRoot(t *testing.T) {
	w := &hlinkWire{t: t}
	w.name(head, "a")
	w.stat(head, 0, 1000, 0o100644, 0, 0)
	w.abbrev(".", 0)
	w.WriteByte(0)
	if _, err := readAll(protocol.NewFlistReader(w, 30, false)); err == nil || !strings.Contains(err.Error(), "transfer-root") {
		t.Errorf("read error = %v, want the transfer-root refusal", err)
	}
}

// TestFlistHardlinkSameDevice checks that below protocol 30, where a hard link is identified by device and inode, a repeated device number is left off the wire.
func TestFlistHardlinkSameDevice(t *testing.T) {
	for _, version := range []int{28, 29} {
		var buf bytes.Buffer
		w := protocol.NewFlistWriter(&buf, version, false)
		for _, name := range []string{"a", "b"} {
			if err := w.WriteEntry(&protocol.FlistEntry{Name: name, Mode: 0o100644, Nlink: 2, Dev: 7, Ino: 42}); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
		if err := w.WriteEndMarker(0); err != nil {
			t.Fatalf("write end: %v", err)
		}
		got, err := readAll(protocol.NewFlistReader(&buf, version, false))
		if err != nil || len(got) != 2 {
			t.Fatalf("protocol %d: read %d entries, %v", version, len(got), err)
		}
		if got[1].Dev != 7 || got[1].Ino != 42 {
			t.Errorf("protocol %d: second link = dev %d ino %d, want 7 42", version, got[1].Dev, got[1].Ino)
		}
	}
}

// TestFlistChecksumLength checks that the oldest protocols put only two bytes of a checksum in the file list.
func TestFlistChecksumLength(t *testing.T) {
	for version, length := range map[int]int{20: 2, 21: 16, 29: 16, 32: 16} {
		var buf bytes.Buffer
		w := protocol.NewFlistWriter(&buf, version, false)
		w.SetAlwaysChecksum(true)
		sum := bytes.Repeat([]byte{0x5a}, length)
		for _, name := range []string{"a", "b"} {
			if err := w.WriteEntry(&protocol.FlistEntry{Name: name, Mode: 0o100644, Checksum: sum}); err != nil {
				t.Fatalf("protocol %d: write: %v", version, err)
			}
		}
		if err := w.WriteEndMarker(0); err != nil {
			t.Fatalf("write end: %v", err)
		}
		if err := w.WriteEntry(&protocol.FlistEntry{Name: "c", Mode: 0o100644, Checksum: sum[:length-1]}); err == nil {
			t.Errorf("protocol %d: a checksum of the wrong length was written", version)
		}
		r := protocol.NewFlistReader(&buf, version, false)
		r.SetAlwaysChecksum(true)
		got, err := readAll(r)
		if err != nil || len(got) != 2 || got[1].Name != "b" || !bytes.Equal(got[1].Checksum, sum) {
			t.Errorf("protocol %d: read %d entries, %v", version, len(got), err)
		}
	}
}
