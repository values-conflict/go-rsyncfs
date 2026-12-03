package protocol

import (
	"bytes"
	"testing"
)

// FuzzReaders feeds arbitrary bytes to every wire reader at an arbitrary protocol version; the only oracle is that nothing panics or runs away.
func FuzzReaders(f *testing.F) {
	f.Add(byte(27), []byte{0xF8, 1, 2, 3, 4, 5, 6})
	f.Add(byte(29), []byte{XmitSameName, 200, 1, 'a'})
	// a hard link group: its first entry, then a reference to it
	f.Add(byte(30-MinProtocolVersion), []byte{XmitExtendedFlags, 0x12, 1, 'a', 0, 0, 0, 0, 0, 0, 0, 0xa4, 0x81, 0, 0, 0, 0, XmitExtendedFlags, 0x02, 1, 'b', 0, 0})
	f.Add(byte(30), []byte("@RSYNCD: 32.0 md5 md4\n"))
	f.Add(byte(32), []byte{0x01, 0x80, 0xFE, 0x80, 1, 2, 3})
	f.Add(byte(32), bytes.Repeat([]byte{0xFF}, 64))
	f.Fuzz(func(t *testing.T, v byte, data []byte) {
		version := MinProtocolVersion + int(v)%(CurrentProtocolVersion-MinProtocolVersion+1)
		r := func() *bytes.Reader { return bytes.NewReader(data) }

		_, _ = ReadVarint(r())
		_, _ = ReadVarlong(r(), 3)
		_, _ = ReadVarlong(r(), 4)
		_, _ = ReadLongInt(r())
		_, _ = ReadVstring(r())
		_, _ = ReadGreeting(r())
		_, _ = ReadArgs(r(), version)
		_, _ = ReadSumHead(r(), version)
		_, _, _ = ReadAuthResponse(r())
		_, _ = ReadAuthChallenge(r())

		ndx, nr := &NdxState{}, r()
		for {
			if _, err := ReadSelector(nr, ndx, version); err != nil {
				break
			}
		}

		for _, varint := range []bool{false, version >= 30} {
			fr := NewFlistReader(r(), version, varint)
			// the high bits of the version byte pick the options which change the layout
			fr.SetAlwaysChecksum(v&0x20 != 0)
			fr.SetAtimes(v&0x40 != 0)
			fr.SetIncRecurse(v&0x80 != 0)
			for {
				if _, err := fr.ReadEntry(); err != nil {
					break
				}
			}
		}

		dr := NewDeltaReader(r())
		for {
			if _, _, isEnd, err := dr.ReadToken(); err != nil || isEnd {
				break
			}
		}
	})
}
