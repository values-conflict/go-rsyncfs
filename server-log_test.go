package rsyncfs

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// TestLogLine checks that what the Server says to a client's log is a whole line which a real client will take: upstream ends the connection for a message of mux.MaxControlPayload bytes or more, and cuts a longer one of its own short, marking where.
func TestLogLine(t *testing.T) {
	t.Parallel()
	const limit = mux.MaxControlPayload - 1 // the longest payload, newline and all
	for _, tt := range []struct {
		name string
		text string
		want int // length of the line; 0 means the text and a newline
	}{
		{"short", "rsync: [sender] oops", 0},
		{"empty", "", 0},
		{"as long as can be", strings.Repeat("a", limit-1), limit},
		{"one too long", strings.Repeat("a", limit), limit},
		{"far too long", strings.Repeat("a", 1<<20), limit},
		// the cut lands inside a two-byte character, which goes with it
		{"cut inside a character", strings.Repeat("a", limit-7) + "é" + strings.Repeat("a", 10), limit - 1},
		{"cut after a character", strings.Repeat("a", limit-8) + "é" + strings.Repeat("a", 10), limit},
		{"nothing but multibyte characters", strings.Repeat("世", 10000), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := logLine(tt.text)
			if len(got) >= mux.MaxControlPayload {
				t.Fatalf("%d bytes, which a real client refuses", len(got))
			}
			if got[len(got)-1] != '\n' {
				t.Errorf("%q does not end the line", got[max(0, len(got)-10):])
			}
			if !utf8.Valid(got) {
				t.Errorf("cut in the middle of a character: %q", got[max(0, len(got)-10):])
			}
			if cut := len(tt.text) > limit-1; cut != strings.HasSuffix(string(got), "[...]\n") {
				t.Errorf("the line ends %q, and the text was cut: %v", got[max(0, len(got)-10):], cut)
			}
			switch {
			case tt.want > 0 && len(got) != tt.want:
				t.Errorf("%d bytes, want %d", len(got), tt.want)
			case tt.want == 0 && len(tt.text) < limit && string(got) != tt.text+"\n":
				t.Errorf("= %q, want the text and a newline", got)
			}
		})
	}
}

// TestServerLogsStayWithinWhatAPeerReads checks the Server's complaint about a path the client chose, the case where quoting a name makes it several times longer: a real client would abort with "multiplexing overflow" rather than report the missing file.
func TestServerLogsStayWithinWhatAPeerReads(t *testing.T) {
	t.Parallel()
	var wire strings.Builder
	st := &transferState{mw: mux.NewWriter(&wire), mod: &ServerModule{Name: "m"}}
	if err := st.fail("link_stat", strings.Repeat("\x01", 1500), errOutsideModule); err != nil {
		t.Fatal(err)
	}
	if err := st.inform("skipping %s", strings.Repeat("\x01", 9000)); err != nil {
		t.Fatal(err)
	}
	r := mux.NewReader(strings.NewReader(wire.String()))
	var logged []string
	r.LogSink = func(_ uint8, text string) { logged = append(logged, text) }
	if _, err := r.Read(make([]byte, 1)); err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("reading the messages: %v", err)
	}
	if len(logged) != 1 || len(r.XferDiagnostics()) != 1 {
		t.Fatalf("a real client would have read %d info and %d error messages, want 1 of each (no overflow)", len(logged), len(r.XferDiagnostics()))
	}
}
