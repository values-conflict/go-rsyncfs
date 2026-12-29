package rsyncfs

// Port of the upstream testsuite test protocol/message-flood-depth.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: read_a_msg() (io.c) answered a MSG_NOOP, MSG_IO_ERROR, or MSG_NO_SEND frame in the middle of reading the stream, and sending that answer could reach perform_io(), which read the next frame by calling read_a_msg() again, each call stacking a buffer of its own.  For MSG_NO_SEND the handler reset its guard against re-entry before it answered, which is what let the recursion go on.  A peer which sent a burst of either, to a daemon which was sending files, exhausted its stack.
//
// Our implementation: mux.Reader absorbs MSG_NOOP and MSG_IO_ERROR frames in a loop (nextData in protocol/mux/mux.go) which neither answers them nor calls itself, so a flood of any length costs no more than reading it.  A message which the data stream cannot absorb by itself (MSG_NO_SEND) is consumed and handed back as a [mux.UnexpectedMsgError], one frame to a read, which the caller may answer (the Client does, in session.request) or give up on (the Server does, by ending the connection).  Nothing is answered from inside the reader, so there is nothing to recurse through, and no frame is held on to once it has been returned.  The Server's own replies are never written from within a read, either: its writes are flushed before its reads (flushBeforeRead in server-send.go).
//
// Oracle: a million MSG_NOOP frames, and as many MSG_IO_ERROR frames with nothing set, are read through and the data behind them arrives, with no error and no I/O error bits; and a hundred thousand MSG_NO_SEND frames come back one by one, each as an error naming its code and carrying its index, and the data behind them is then read as if they had not been there.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestUpstream_MessageFloodDepth_Noop(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(*mux.Writer) error{
		"MSG_NOOP":     func(w *mux.Writer) error { return w.SendMsg(mux.MsgNoop, nil) },
		"MSG_IO_ERROR": func(w *mux.Writer) error { return w.SendMsg(mux.MsgIOError, []byte{0, 0, 0, 0}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var wire bytes.Buffer
			w := mux.NewWriter(&wire)
			for range 1_000_000 {
				if err := send(w); err != nil {
					t.Fatal(err)
				}
			}
			w.Write([]byte("after the flood"))
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			r := mux.NewReader(&wire)
			got, err := io.ReadAll(r)
			if err != nil || string(got) != "after the flood" {
				t.Fatalf("ReadAll = %q, %v", got, err)
			}
			if bits := r.IOError(); bits != 0 {
				t.Errorf("IOError() = %#x after frames which carried none", bits)
			}
		})
	}
}

func TestUpstream_MessageFloodDepth_NoSend(t *testing.T) {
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
