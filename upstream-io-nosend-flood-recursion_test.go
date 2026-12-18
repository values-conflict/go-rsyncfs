package rsyncfs

// Port of the upstream testsuite test io-nosend-flood-recursion_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: the sibling of io-noop-flood-recursion, reached through MSG_NO_SEND.  Its handler in read_a_msg() reset the guard against re-entry before it answered, and the answer could reach perform_io() and so read_a_msg() again, so a burst of MSG_NO_SEND frames sent to a daemon which was sending files recursed until the stack ran out.
//
// Our implementation: a message which the data stream cannot absorb by itself is consumed and handed back as a [mux.UnexpectedMsgError], one frame to a read, which the caller may answer (the Client does, in session.request) or give up on (the Server does, by ending the connection).  Nothing is answered from inside the reader, so there is nothing to recurse through, and no frame is held on to once it has been returned.
//
// Oracle: a hundred thousand MSG_NO_SEND frames come back one by one, each as an error naming its code and carrying its index, and the data behind them is then read as if they had not been there.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestUpstream_IoNosendFloodRecursion(t *testing.T) {
	t.Parallel()
	const frames = 100_000
	var wire bytes.Buffer
	w := mux.NewWriter(&wire)
	for i := range frames {
		if err := w.SendMsg(mux.MsgNoSend, binary.LittleEndian.AppendUint32(nil, uint32(i))); err != nil {
			t.Fatal(err)
		}
	}
	w.Write([]byte("after the flood"))
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	r := mux.NewReader(&wire)
	buf := make([]byte, 64)
	for i := range frames {
		_, err := r.Read(buf)
		var msg *mux.UnexpectedMsgError
		if !errors.As(err, &msg) || msg.Code != mux.MsgNoSend || binary.LittleEndian.Uint32(msg.Payload) != uint32(i) {
			t.Fatalf("read %d: %#v, want the MSG_NO_SEND frame for %d", i, err, i)
		}
	}
	n, err := r.Read(buf)
	if err != nil || string(buf[:n]) != "after the flood" {
		t.Fatalf("read after the flood = %q, %v", buf[:n], err)
	}
}
