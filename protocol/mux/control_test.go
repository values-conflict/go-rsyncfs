package mux

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestReader_AbsorbsInbandControl checks that control frames a peer may send at any moment are absorbed without disturbing the data stream.
func TestReader_AbsorbsInbandControl(t *testing.T) {
	var wire bytes.Buffer
	w := NewWriter(&wire)
	w.Write([]byte("ab"))
	w.SendMsg(MsgIOTimeout, []byte{0x58, 0x02, 0, 0})
	w.SendMsg(MsgIOError, []byte{1, 0, 0, 0})
	w.SendMsg(MsgNoop, nil)
	w.SendMsg(MsgIOError, []byte{2, 0, 0, 0})
	w.Write([]byte("cd"))
	w.Flush()

	r := NewReader(&wire)
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "abcd" {
		t.Fatalf("ReadAll = %q, %v", got, err)
	}
	if bits := r.IOError(); bits != 3 {
		t.Errorf("IOError() = %d, want the union 3", bits)
	}
}

func TestReader_UnexpectedMessage(t *testing.T) {
	var wire bytes.Buffer
	w := NewWriter(&wire)
	w.SendMsg(MsgNoSend, []byte{7, 0, 0, 0})
	w.Write([]byte("after"))
	w.Flush()

	r := NewReader(&wire)
	_, err := r.Read(make([]byte, 16))
	var msg *UnexpectedMsgError
	if !errors.As(err, &msg) || msg.Code != MsgNoSend || binary.LittleEndian.Uint32(msg.Payload) != 7 {
		t.Fatalf("Read error = %#v, want the MSG_NO_SEND frame", err)
	}
	if !strings.Contains(err.Error(), "102") {
		t.Errorf("error %q does not name the message code", err)
	}
	// the frame is consumed, so the stream carries on
	if got, err := io.ReadAll(r); err != nil || string(got) != "after" {
		t.Errorf("ReadAll = %q, %v", got, err)
	}
}

func TestReader_RejectsHostileFrames(t *testing.T) {
	errorExit := &bytes.Buffer{}
	NewWriter(errorExit).SendMsg(MsgErrorExit, []byte{12, 0, 0, 0})
	for name, wire := range map[string][]byte{
		"tag below the multiplex base": {1, 0, 0, 0x03, 'x'},
		"short io error payload":       {1, 0, 0, 7 + MsgIOError, 'x'},
		"error exit":                   errorExit.Bytes(),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewReader(bytes.NewReader(wire)).Read(make([]byte, 16)); err == nil || err == io.EOF {
				t.Errorf("Read error = %v, want a protocol error", err)
			}
		})
	}
}

// TestReader_BoundsDiagnostics checks that a peer cannot grow our memory without bound by complaining forever.
func TestReader_BoundsDiagnostics(t *testing.T) {
	var wire bytes.Buffer
	w := NewWriter(&wire)
	for range 10000 {
		w.SendMsg(MsgErrorXfer, bytes.Repeat([]byte("x"), 100))
	}
	r := NewReader(&wire)
	_, _ = r.Read(make([]byte, 16))
	if n := len(r.XferDiagnostics()); n == 0 || n > 100 {
		t.Errorf("kept %d diagnostics", n)
	}
}

// TestReader_RefusesLongControlMessages checks that a control message longer than upstream reads is an error however it is spelled, without reading it.
func TestReader_RefusesLongControlMessages(t *testing.T) {
	for _, code := range []uint8{MsgInfo, MsgError, MsgErrorXfer, MsgWarning, MsgDeleted, MsgNoSend, 77} {
		t.Run(strconv.Itoa(int(code)), func(t *testing.T) {
			var wire bytes.Buffer
			writeRawFrame(&wire, code, bytes.Repeat([]byte("x"), MaxControlPayload))
			wire.WriteString("unread")
			_, err := NewReader(&wire).Read(make([]byte, 16))
			if !errors.Is(err, ErrPayloadTooLarge) || !strings.Contains(err.Error(), "multiplexing overflow") {
				t.Fatalf("Read error = %v, want multiplexing overflow wrapping ErrPayloadTooLarge", err)
			}
			if wire.Len() != len("unread")+MaxControlPayload {
				t.Errorf("%d bytes of the message were read before it was refused", wire.Len()-len("unread")-MaxControlPayload)
			}
		})
	}
}

// TestReader_TakesTheLongestControlMessage checks the boundary: one byte short of the limit is what upstream still reads.
func TestReader_TakesTheLongestControlMessage(t *testing.T) {
	var wire bytes.Buffer
	var got string
	writeRawFrame(&wire, MsgInfo, bytes.Repeat([]byte("x"), MaxControlPayload-1))
	writeRawFrame(&wire, MsgData, []byte("after"))
	r := NewReader(&wire)
	r.LogSink = func(_ uint8, text string) { got = text }
	if data, err := io.ReadAll(r); err != nil || string(data) != "after" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
	if len(got) != MaxControlPayload-1 {
		t.Errorf("LogSink saw %d bytes, want %d", len(got), MaxControlPayload-1)
	}
}

// TestReader_LongFramesAreNotPreallocated checks that a header which claims 16MB holds no more memory than the bytes which follow it, and that long frames which do arrive are read whole.
func TestReader_LongFramesAreNotPreallocated(t *testing.T) {
	t.Run("claim", func(t *testing.T) {
		var wire bytes.Buffer
		wire.Write([]byte{0xFF, 0xFF, 0xFF, mplexBase + MsgData}) // a frame of 2^24-1 bytes
		wire.WriteString("only a little")

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := NewReader(&wire).Read(make([]byte, 16))
		runtime.ReadMemStats(&after)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Read error = %v, want a truncated frame", err)
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
			t.Errorf("a claim of 16MB with 13 bytes behind it allocated %d bytes", grew)
		}
	})
	t.Run("long frames arrive whole", func(t *testing.T) {
		for _, size := range []int{readStep - 1, readStep, readStep + 1, 3*readStep + 5, 1 << 20} {
			want := make([]byte, size)
			for i := range want {
				want[i] = byte(i * 7)
			}
			var wire bytes.Buffer
			writeRawFrame(&wire, MsgData, want)
			got, err := NewReader(&wire).ReadDataChunk()
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("size %d: %d bytes back, err %v", size, len(got), err)
			}
		}
	})
}

// failingWriter fails every write after the first n bytes, as a connection which drops half way through a frame does.
type failingWriter struct {
	n    int
	sent bytes.Buffer
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.sent.Len()+len(p) > f.n {
		keep := max(0, f.n-f.sent.Len())
		f.sent.Write(p[:keep])
		return keep, errors.New("connection dropped")
	}
	return f.sent.Write(p)
}

// TestWriter_FailureIsFinal checks that a frame which went out in part is not followed by another which would start in the middle of it.
func TestWriter_FailureIsFinal(t *testing.T) {
	fw := &failingWriter{n: 6}
	w := NewWriter(fw)
	w.Write([]byte("0123456789"))
	first := w.Flush()
	if first == nil {
		t.Fatal("Flush after a short write succeeded")
	}
	sent := fw.sent.Len()
	for name, call := range map[string]func() error{
		"Flush":   w.Flush,
		"Write":   func() error { _, err := w.Write([]byte("more")); return err },
		"SendMsg": func() error { return w.SendMsg(MsgInfo, []byte("log\n")) },
	} {
		if err := call(); err != first {
			t.Errorf("%s after the failure = %v, want %v", name, err, first)
		}
	}
	if fw.sent.Len() != sent {
		t.Errorf("%d more bytes were written after the stream tore", fw.sent.Len()-sent)
	}

	// an oversized payload is the caller's mistake, not the stream's, and does not poison it
	ok := NewWriter(io.Discard)
	if err := ok.SendMsg(MsgInfo, make([]byte, 1<<24)); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("SendMsg of 16MB = %v, want ErrPayloadTooLarge", err)
	}
	if err := ok.SendMsg(MsgInfo, []byte("fine\n")); err != nil {
		t.Errorf("SendMsg after an oversized one = %v", err)
	}
}
