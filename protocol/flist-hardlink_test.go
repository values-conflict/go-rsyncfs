package protocol_test

import (
	"bytes"
	"fmt"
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

// TestFlistHardlinkWrite checks that from protocol 30 the files with several links are written in groups, and that a later member of a group stands for the first one's metadata, including as far as the entries which follow it are concerned.
func TestFlistHardlinkWrite(t *testing.T) {
	sumA, sumB := bytes.Repeat([]byte{0xaa}, 16), bytes.Repeat([]byte{0xbb}, 16)
	first := protocol.FlistEntry{Name: "a", Mode: 0o100640, Size: 5, Mtime: 1000, Atime: 1100, UID: 7, GID: 8, Nlink: 2, Dev: 1, Ino: 10, Checksum: sumA}
	other := protocol.FlistEntry{Name: "x", Mode: 0o100600, Size: 6, Mtime: 2000, Atime: 2100, UID: 1, GID: 2, Checksum: sumB}
	// the same file as "a", though it claims otherwise
	changed := protocol.FlistEntry{Name: "b", Mode: 0o100700, Size: 99, Mtime: 3000, Atime: 3100, UID: 3, GID: 4, Nlink: 2, Dev: 1, Ino: 10, Checksum: sumB}
	likeChanged := changed
	likeChanged.Name, likeChanged.Nlink = "c", 1
	likeFirst := first
	likeFirst.Name, likeFirst.Nlink = "d", 1
	elsewhere := first
	elsewhere.Name, elsewhere.Dev = "e", 2
	dir := protocol.FlistEntry{Name: "f", Mode: 0o040755, Nlink: 3, Dev: 1, Ino: 20}
	dirAgain := dir
	dirAgain.Name = "g"
	link := protocol.FlistEntry{Name: "l", Mode: 0o120777, Size: 1, Mtime: 1000, LinkTarget: "a", Nlink: 2, Dev: 1, Ino: 30}
	linkAgain := link
	linkAgain.Name = "m"
	entries := []protocol.FlistEntry{first, other, changed, likeChanged, likeFirst, elsewhere, dir, dirAgain, link, linkAgain}

	// what the reader is to make of them: the index of each group's first entry, and the entry whose metadata each one has
	groups := map[string]int32{"a": 0, "b": 0, "e": 5, "l": 8, "m": 8}
	standIns := map[string]protocol.FlistEntry{"b": first, "m": link}

	for _, version := range []int{30, 31, 32} {
		for _, varint := range []bool{false, true} {
			for _, preserve := range []bool{true, false} {
				t.Run(fmt.Sprintf("protocol %d, varint %v, preserve %v", version, varint, preserve), func(t *testing.T) {
					var buf bytes.Buffer
					w := protocol.NewFlistWriter(&buf, version, varint)
					w.SetPreserveHardlinks(preserve)
					w.SetAlwaysChecksum(true)
					w.SetAtimes(true)
					for _, e := range entries {
						if err := w.WriteEntry(&e); err != nil {
							t.Fatalf("write %s: %v", e.Name, err)
						}
					}
					if err := w.WriteEndMarker(0); err != nil {
						t.Fatalf("write end: %v", err)
					}

					r := protocol.NewFlistReader(&buf, version, varint)
					r.SetPreserveHardlinks(preserve)
					r.SetAlwaysChecksum(true)
					r.SetAtimes(true)
					got, err := readAll(r)
					if err != nil || len(got) != len(entries) {
						t.Fatalf("read %d entries, %v", len(got), err)
					}
					for i, want := range entries {
						ndx, grouped := groups[want.Name]
						grouped = grouped && preserve
						if standIn, ok := standIns[want.Name]; ok && preserve {
							standIn.Name = want.Name
							want = standIn
						}
						e := got[i]
						if e.Hlinked != grouped || grouped && e.HlinkNdx != ndx {
							t.Errorf("%s: group = %v/%d, want %v/%d", want.Name, e.Hlinked, e.HlinkNdx, grouped, ndx)
						}
						if e.Name != want.Name || e.Mode != want.Mode || e.Size != want.Size || e.Mtime != want.Mtime || e.UID != want.UID || e.GID != want.GID || e.LinkTarget != want.LinkTarget {
							t.Errorf("entry %d = %+v, want %+v", i, *e, want)
						}
						if want.Mode&0o170000 != 0o040000 && e.Atime != want.Atime {
							t.Errorf("%s: atime = %d, want %d", want.Name, e.Atime, want.Atime)
						}
						if want.Mode&0o170000 == 0o100000 && !bytes.Equal(e.Checksum, want.Checksum) {
							t.Errorf("%s: checksum = %x, want %x", want.Name, e.Checksum, want.Checksum)
						}
					}
				})
			}
		}
	}
}

// TestFlistHardlinkWriteAbbreviated pins the bytes of a later member of a group: its flags, name, and the index of the first.
func TestFlistHardlinkWriteAbbreviated(t *testing.T) {
	var buf bytes.Buffer
	w := protocol.NewFlistWriter(&buf, 30, false)
	entry := protocol.FlistEntry{Name: "a", Mode: 0o100644, Size: 5, Mtime: 1000, Nlink: 2, Dev: 1, Ino: 10}
	if err := w.WriteEntry(&entry); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf.Reset()
	entry.Name = "b"
	if err := w.WriteEntry(&entry); err != nil {
		t.Fatalf("write: %v", err)
	}
	want := &hlinkWire{t: t}
	// upstream sets the "same as before" flags of such an entry too, though no fields follow for them to leave out
	want.name(protocol.XmitHlinked|sameStat, "b")
	want.must(protocol.WriteVarint(want, 0))
	if !bytes.Equal(buf.Bytes(), want.Bytes()) {
		t.Errorf("abbreviated entry = % x, want % x", buf.Bytes(), want.Bytes())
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
