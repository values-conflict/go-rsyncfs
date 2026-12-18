package rsyncfs

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

func TestServerMaxBlockLength(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		set  int
		want int32
	}{
		{"unset", 0, DefaultMaxBlockLength},
		{"negative", -1, DefaultMaxBlockLength},
		{"shorter than the default", 1000, 1000},
		{"longer than the default", 1 << 28, 1 << 28},
		{"as long as the wire has room for", math.MaxInt32, math.MaxInt32},
		{"longer than the wire has room for", math.MaxInt32 + 1, math.MaxInt32},
	} {
		if got := (&Server{MaxBlockLength: tt.set}).maxBlockLength(); got != tt.want {
			t.Errorf("%s: MaxBlockLength %d gives %d, want %d", tt.name, tt.set, got, tt.want)
		}
	}
}

// sumHeadOf is a sum head of the given block length for a file of one block, followed by the checksums of that block.
func sumHeadOf(blength int32) []byte {
	var b bytes.Buffer
	for _, v := range []int32{1, blength, 16, blength / 2} {
		protocol.WriteInt32(&b, v)
	}
	b.Write(make([]byte, 4+16))
	return b.Bytes()
}

// TestReceiveSumsRefusesLongBlocks checks the limit at its edge: a block as long as the limit is taken, one byte longer is refused by name, and the client is told why before the connection ends.
func TestReceiveSumsRefusesLongBlocks(t *testing.T) {
	t.Parallel()
	const limit = 100000
	for _, tt := range []struct {
		blength int32
		ok      bool
	}{
		{1, true},
		{limit - 1, true},
		{limit, true},
		{limit + 1, false},
		{1 << 29, false},
	} {
		var wire bytes.Buffer
		st := &transferState{in: bytes.NewReader(sumHeadOf(tt.blength)), ver: 27, maxBlock: limit, mw: mux.NewWriter(&wire)}
		sh, sums, err := st.receiveSums(false)
		if tt.ok {
			if err != nil || sh.BLength != tt.blength || len(sums) != 1 {
				t.Errorf("block length %d: %+v, %d sums, %v; want it taken", tt.blength, sh, len(sums), err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "refused request") {
			t.Errorf("block length %d: error %v, want a refusal", tt.blength, err)
			continue
		}
		// reading to the end of what was sent collects what the client was told
		r := mux.NewReader(&wire)
		_, _ = r.Read(make([]byte, 1))
		if told := strings.Join(r.XferDiagnostics(), ""); !strings.Contains(told, "block length") || !strings.Contains(told, "100000") {
			t.Errorf("block length %d: the client was told %q, want a message with the length and the limit", tt.blength, told)
		}
	}
}
