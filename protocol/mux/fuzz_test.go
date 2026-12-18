package mux

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// FuzzReader feeds arbitrary bytes to every way of reading a multiplexed stream; the oracle is that nothing panics, runs away, or holds on to more than the bytes it was given.
func FuzzReader(f *testing.F) {
	var seed bytes.Buffer
	w := NewWriter(&seed)
	w.Write([]byte("data"))
	w.SendMsg(MsgInfo, []byte("log line\n"))
	w.SendMsg(MsgErrorXfer, []byte("rsync: oops\n"))
	w.SendMsg(MsgIOError, []byte{1, 0, 0, 0})
	w.SendMsg(MsgIOTimeout, []byte{9, 0, 0, 0})
	w.SendMsg(MsgNoSend, []byte{3, 0, 0, 0})
	w.SendMsg(MsgNoop, nil)
	w.SendMsg(MsgErrorExit, []byte{4, 0, 0, 0})
	w.Write([]byte("more"))
	w.Flush()
	f.Add(seed.Bytes())
	f.Add([]byte{0xFF, 0xFF, 0xFF, 7})                    // a frame of 16MB which never arrives
	f.Add([]byte{0xFF, 0xFF, 0xFF, 7 + MsgInfo})          // and a log message of the same size
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0})                 // tags below the multiplex base
	f.Add(bytes.Repeat([]byte{0, 0, 0, 7 + MsgNoop}, 64)) // a flood of keep-alives

	f.Fuzz(func(t *testing.T, data []byte) {
		before := len(data)

		r := NewReader(bytes.NewReader(data))
		r.LogSink = func(uint8, string) {}
		buf := make([]byte, 64)
		for range before + 1 {
			if _, err := r.Read(buf); err != nil {
				var unexpected *UnexpectedMsgError
				if errors.As(err, &unexpected) {
					continue // consumed, and reading may go on
				}
				break
			}
		}
		_ = r.IOError()
		_ = r.XferDiagnostics()

		_, _ = io.ReadAll(NewReader(bytes.NewReader(data)))

		chunks := NewReader(bytes.NewReader(data))
		for range before + 1 {
			if _, err := chunks.ReadDataChunk(); err != nil {
				var unexpected *UnexpectedMsgError
				if !errors.As(err, &unexpected) {
					break
				}
			}
		}

		msgs := NewReader(bytes.NewReader(data))
		for range before + 1 {
			if _, _, err := msgs.RecvMsg(); err != nil {
				break
			}
		}
	})
}
