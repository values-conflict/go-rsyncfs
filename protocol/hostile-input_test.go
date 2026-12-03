package protocol

import (
	"bytes"
	"encoding/binary"
	"io"
	"runtime"
	"strings"
	"testing"
)

// repeat is an endless stream of one byte which gives up after limit bytes, so a reader with no bound of its own fails the test instead of consuming all memory.
type repeat struct {
	b     byte
	n     int
	limit int
}

func (r *repeat) Read(p []byte) (int, error) {
	if r.n >= r.limit {
		return 0, io.EOF
	}
	for i := range p {
		p[i] = r.b
	}
	r.n += len(p)
	return len(p), nil
}

func le32(vals ...int32) []byte {
	var b []byte
	for _, v := range vals {
		b = binary.LittleEndian.AppendUint32(b, uint32(v))
	}
	return b
}

// TestHostileInput checks that wire input a hostile peer can send produces an error, never a panic.
func TestHostileInput(t *testing.T) {
	tests := []struct {
		name string
		read func() error
	}{
		{"varint with five extra bytes", func() error {
			_, err := ReadVarint(bytes.NewReader([]byte{0xF8, 1, 2, 3, 4, 5, 6}))
			return err
		}},
		{"varint with six extra bytes", func() error {
			_, err := ReadVarint(bytes.NewReader([]byte{0xFC, 1, 2, 3, 4, 5, 6}))
			return err
		}},
		{"varlong past eight bytes", func() error {
			_, err := ReadVarlong(bytes.NewReader(bytes.Repeat([]byte{0xFF}, 20)), 4)
			return err
		}},
		{"file list name prefix longer than the previous name", func() error {
			_, err := NewFlistReader(bytes.NewReader([]byte{XmitSameName, 200, 1, 'a'}), 27, false).ReadEntry()
			return err
		}},
		{"file list symlink target longer than a path", func() error {
			var buf bytes.Buffer
			buf.Write([]byte{XmitTopDir, 1, 'l'})
			buf.Write(le32(0, 0))           // size, mtime
			buf.Write(le32(0o120777, 0, 0)) // mode, uid, gid
			buf.Write(le32(1 << 30))        // target length
			_, err := NewFlistReader(&buf, 27, false).ReadEntry()
			if err != nil && !strings.Contains(err.Error(), "overflow") {
				return nil // failed for the wrong reason: it tried to read the whole target
			}
			return err
		}},
		{"sum head remainder below zero", func() error {
			_, err := ReadSumHead(bytes.NewReader(le32(1, 700, 16, -100000)), 29)
			return err
		}},
		{"sum head remainder past the block length", func() error {
			_, err := ReadSumHead(bytes.NewReader(le32(1, 700, 16, 701)), 29)
			return err
		}},
		{"greeting line with no end", func() error {
			r := &repeat{b: 'x', limit: 1 << 20}
			_, err := ReadGreeting(r)
			if r.n >= r.limit {
				return nil // unbounded
			}
			return err
		}},
		{"argument with no end", func() error {
			r := &repeat{b: 'x', limit: 1 << 20}
			_, err := ReadArgs(r, 32)
			if r.n >= r.limit {
				return nil // unbounded
			}
			return err
		}},
		{"arguments with no end", func() error {
			r := strings.NewReader(strings.Repeat("a\x00", 100000) + "\x00")
			_, err := ReadArgs(r, 32)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.read(); err == nil {
				t.Error("accepted, want an error")
			}
		})
	}
}

// TestDeltaReaderHugeLiteralClaim checks that a literal token's length, which is only a claim until the bytes arrive, does not size an allocation.
func TestDeltaReaderHugeLiteralClaim(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	dr := NewDeltaReader(bytes.NewReader(append(le32(1<<30), "short"...)))
	if _, _, _, err := dr.ReadToken(); err == nil {
		t.Error("truncated literal accepted")
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 16<<20 {
		t.Errorf("allocated %d bytes for a literal which never arrived", grew)
	}
}
