package rsyncfs

// Port of the upstream testsuite test msg-io-timeout-zero_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2"), and the wire half of msg-io-timeout-overflow_test.py.
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream tests catch: MSG_IO_TIMEOUT lets a daemon ask a client to adopt a shorter I/O timeout than its own.  A server which sent a timeout of 0 used to switch the client's --timeout off, after which it could hold the client for ever, and one which sent a value near INT_MAX overflowed the arithmetic on it into a busy loop.  Both are the client acting on a number from its peer without a look at it.
//
// Our implementation: it never acts on one.  Deadlines are the business of whoever owns the transport (a net.Conn's SetDeadline, set up in Client.Dial or around the connection handed to Server.HandleConnection), and mux.Reader absorbs MSG_IO_TIMEOUT without recording it, so there is no state for a peer to set and no arithmetic to overflow (nextData in protocol/mux/mux.go).
//
// Oracle: frames carrying 0, 1, a value near the largest int32, the largest uint32, and no number at all go by without an error, without an effect on the I/O error bits, and with the data around them intact.

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestUpstream_MsgIoTimeoutZero(t *testing.T) {
	t.Parallel()
	var wire bytes.Buffer
	w := mux.NewWriter(&wire)
	w.Write([]byte("before "))
	for _, payload := range [][]byte{
		binary.LittleEndian.AppendUint32(nil, 0),
		binary.LittleEndian.AppendUint32(nil, 1),
		binary.LittleEndian.AppendUint32(nil, 1<<31-1),
		binary.LittleEndian.AppendUint32(nil, 1<<32-1),
		nil,
	} {
		if err := w.SendMsg(mux.MsgIOTimeout, payload); err != nil {
			t.Fatal(err)
		}
	}
	w.Write([]byte("after"))
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	r := mux.NewReader(&wire)
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "before after" {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	if bits := r.IOError(); bits != 0 {
		t.Errorf("IOError() = %#x after frames which were not about errors", bits)
	}
}
