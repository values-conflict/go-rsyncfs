package mux

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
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
