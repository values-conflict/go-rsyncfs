package protocol

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// TestFlistEndMarkerIOError checks that the sender reports I/O errors in the end-of-list marker, in a different shape with and without varint flags (upstream write_end_of_flist).
func TestFlistEndMarkerIOError(t *testing.T) {
	tests := []struct {
		name   string
		varint bool
		wire   []byte
		want   int
	}{
		{"varint flags, clean", true, []byte{0, 0}, 0},
		{"varint flags, error", true, []byte{0, IOERRGeneral}, IOERRGeneral},
		{"varint flags, undefined bits are masked", true, []byte{0, 0x79}, IOERRGeneral},
		{"byte flags, clean", false, []byte{0}, 0},
		{"byte flags, error", false, []byte{XmitExtendedFlags, XmitIoErrorEndlist >> 8, IOERRVanished}, IOERRVanished},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := bytes.NewReader(tt.wire)
			fr := NewFlistReader(r, 31, tt.varint)
			if _, err := fr.ReadEntry(); err != io.EOF {
				t.Fatalf("ReadEntry error = %v, want io.EOF", err)
			}
			if got := fr.IOError(); got != tt.want {
				t.Errorf("IOError() = %d, want %d", got, tt.want)
			}
			if r.Len() != 0 {
				t.Errorf("%d bytes of the marker left unread", r.Len())
			}
		})
	}
}

// TestFlistTruncated checks that io.EOF from ReadEntry means the list ended, so that a stream which merely stopped is not mistaken for that.
func TestFlistTruncated(t *testing.T) {
	var buf bytes.Buffer
	w := NewFlistWriter(&buf, 31, true)
	if err := w.WriteEntry(&FlistEntry{Name: "a", Mode: 0o100644}); err != nil {
		t.Fatalf("WriteEntry: %v", err)
	}
	whole := buf.Len()
	if err := w.WriteEndMarker(0); err != nil {
		t.Fatalf("WriteEndMarker: %v", err)
	}
	for cut := range buf.Len() {
		fr := NewFlistReader(bytes.NewReader(buf.Bytes()[:cut]), 31, true)
		_, err := fr.ReadEntry()
		if cut >= whole {
			_, err = fr.ReadEntry()
		}
		if err == nil || errors.Is(err, io.EOF) {
			t.Errorf("list cut to %d bytes: error %v, want a truncation error", cut, err)
		}
	}
}
