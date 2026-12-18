package rsyncfs

// Port of the upstream testsuite test ki62-io-error-mask_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test is for: a MSG_IO_ERROR frame carries a bitmask, which io.c ORs into the local io_error, and which is then sent on to the next peer in line.  Taken as it came, a malicious peer could set bits which mean nothing, and have them stored and passed along, so the fix keeps only the bits which are defined (IOERR_VALID_MASK).  The upstream test only kills a sender to see that the receiver exits with a status it knows, and says itself that it does not try the mask.
//
// Our implementation: mux.Reader keeps the union of what it was sent, as sent, and says so (IOError), and the code which acts on it masks it with protocol.IOERRValidMask first: readList (client-list.go) for what the daemon says of its file list, and FlistReader for the bits in the list itself.  The bits then decide whether a listing is called incomplete, which is the one thing the library does with them.
//
// Oracle: a daemon's MSG_IO_ERROR which sets only bits which are not defined leaves a listing complete, and each defined bit, with or without undefined ones around it, makes it an [ErrIncompleteList].

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestUpstream_Ki62IoErrorMask(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		bits       uint32
		incomplete bool
	}{
		{"no bits", 0, false},
		{"only undefined bits", 0xFFFFFFF8, false},
		{"one undefined bit", 1 << 31, false},
		{"general", protocol.IOERRGeneral, true},
		{"vanished", protocol.IOERRVanished, true},
		{"delete limit", protocol.IOERRDelLimit, true},
		{"a defined bit among undefined ones", 0xFFFFFFF8 | protocol.IOERRVanished, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var wire bytes.Buffer
			w := mux.NewWriter(&wire)
			if err := w.SendMsg(mux.MsgIOError, binary.LittleEndian.AppendUint32(nil, tt.bits)); err != nil {
				t.Fatal(err)
			}
			w.Write(flistOf(t, "a").Bytes())
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			mr := mux.NewReader(&wire)
			s := &session{version: 31, varintFlist: true, in: mr, mr: mr}
			entries, incomplete, err := s.readList(query{path: ".", contents: true})
			if err != nil || len(entries) != 1 {
				t.Fatalf("readList = %d entries, %v", len(entries), err)
			}
			if got := errors.Is(incomplete, ErrIncompleteList); got != tt.incomplete {
				t.Errorf("incomplete = %v after %#x, want %v", incomplete, tt.bits, tt.incomplete)
			}
		})
	}
}
