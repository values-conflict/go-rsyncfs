package rsyncfs

// Port of the upstream testsuite test io-noop-flood-recursion_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: read_a_msg() (io.c) answered a MSG_NOOP or MSG_IO_ERROR frame in the middle of reading the stream, and sending that answer could reach perform_io(), which read the next frame by calling read_a_msg() again, each call stacking a buffer of its own.  A peer which sent a burst of them exhausted the stack of a daemon which was sending files.
//
// Our implementation: mux.Reader absorbs those frames in a loop (nextData in protocol/mux/mux.go) which neither answers them nor calls itself, so a flood of any length costs no more than reading it.  The Server's own replies are never written from within a read, either: its writes are flushed before its reads (flushBeforeRead in server-send.go).
//
// Oracle: a million MSG_NOOP frames, and as many MSG_IO_ERROR frames with nothing set, are read through and the data behind them arrives, with no error and no I/O error bits.

import (
	"bytes"
	"io"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestUpstream_IoNoopFloodRecursion(t *testing.T) {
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
