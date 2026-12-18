package rsyncfs

// Port of the upstream testsuite test delete-missing-args-files-from_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: with --delete-missing-args, a name which is missing on the sender is sent as a file list entry with a mode of 0, the generator's signal to delete it at the receiver.  A check added to recv_file_entry() for modes which are none of the file types refused that one too, so the receiver gave up on the whole transfer with "invalid file mode" before any deleting was done.  The fix lets the mode 0 through and keeps refusing the rest.
//
// Our implementation: protocol.FlistReader makes the same exception (readEntryBody in protocol/flist-reader.go).  A caller reading the list of a peer which does delete things (a client of some other daemon, or a tool reading what a batch holds) has to be able to read past one, and the entry says what it is: a name and a mode of 0, with nothing about it to be taken for a file.
//
// Oracle: a list with a mode 0 entry between two ordinary ones reads back whole, in every protocol, with the entry's mode 0; and a mode with a bit pattern for a file type which does not exist is still refused, so that the exception is no wider than the one value.

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

func TestUpstream_DeleteMissingArgsFilesFrom(t *testing.T) {
	t.Parallel()
	for _, version := range []int{27, 29, 30, 31, 33} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			varint := version >= 30
			var wire bytes.Buffer
			w := protocol.NewFlistWriter(&wire, version, varint)
			names := []string{"before", "gone", "later"}
			modes := []uint32{0o100644, 0, 0o100644}
			for i, name := range names {
				if err := w.WriteEntry(&protocol.FlistEntry{Name: name, Mode: modes[i], Mtime: 1e9, Size: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.WriteEndMarker(0); err != nil {
				t.Fatal(err)
			}

			r := protocol.NewFlistReader(&wire, version, varint)
			for i := range names {
				e, err := r.ReadEntry()
				if err != nil || e.Name != names[i] || e.Mode != modes[i] {
					t.Fatalf("entry %d = %+v, %v; want %q with mode %#o", i, e, err, names[i], modes[i])
				}
			}
			if _, err := r.ReadEntry(); !errors.Is(err, io.EOF) {
				t.Errorf("after the entries: %v, want the end of the list", err)
			}
		})
	}

	t.Run("a mode which is no file type", func(t *testing.T) {
		t.Parallel()
		var wire bytes.Buffer
		w := protocol.NewFlistWriter(&wire, 31, true)
		// the type bits 0o170000 are none of the seven there are
		if err := w.WriteEntry(&protocol.FlistEntry{Name: "bad", Mode: 0o170000 | 0o644, Mtime: 1e9}); err != nil {
			t.Fatal(err)
		}
		if _, err := protocol.NewFlistReader(&wire, 31, true).ReadEntry(); err == nil {
			t.Fatal("ReadEntry accepted a mode which is no file type")
		}
	})
}
