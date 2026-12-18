package protocol

import (
	"fmt"
	"strings"
	"testing"
)

// Tests of the limits which keep a daemon from choosing how much a client reads or keeps while it is still saying hello.

func TestReadModuleList_Limits(t *testing.T) {
	t.Parallel()
	listing := func(modules int) string {
		var b strings.Builder
		for i := range modules {
			fmt.Fprintf(&b, "mod%-12d\tcomment\n", i)
		}
		return b.String()
	}
	for _, tt := range []struct {
		name    string
		wire    string
		want    int // the modules, when wantErr is empty
		wantErr string
	}{
		{"as many modules as are kept", listing(maxModules) + "@RSYNCD: EXIT\n", maxModules, ""},
		{"one more", listing(maxModules+1) + "@RSYNCD: EXIT\n", 0, "module list too long"},
		// none of these is a module, so none is kept, but a client does not read them for ever
		{"a message of the day without end", strings.Repeat("welcome\n", maxHandshakeLines+1), 0, "too many lines"},
		{"a message of the day which does end", strings.Repeat("welcome\n", 1000) + listing(2) + "@RSYNCD: EXIT\n", 2, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ReadModuleList(strings.NewReader(tt.wire), 31)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("ReadModuleList: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("ReadModuleList error = %v, want %q", err, tt.wantErr)
			case tt.wantErr == "" && len(got) != tt.want:
				t.Fatalf("ReadModuleList = %d modules, want %d", len(got), tt.want)
			}
		})
	}
}

func TestReadAuthChallenge_Limits(t *testing.T) {
	t.Parallel()
	// a message of the day is skipped, however long it is, so long as it ends
	if got, err := ReadAuthChallenge(strings.NewReader(strings.Repeat("welcome\n", 1000) + "@RSYNCD: AUTHREQD abc\n")); err != nil || got != "abc" {
		t.Fatalf("ReadAuthChallenge = %q, %v; want the challenge after a long message of the day", got, err)
	}
	_, err := ReadAuthChallenge(strings.NewReader(strings.Repeat("welcome\n", maxHandshakeLines+1)))
	if err == nil || !strings.Contains(err.Error(), "too many lines") {
		t.Fatalf("ReadAuthChallenge error = %v, want a refusal to read a message of the day for ever", err)
	}
}
