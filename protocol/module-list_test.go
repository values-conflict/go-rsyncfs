package protocol

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestReadModuleList(t *testing.T) {
	const listing = "welcome to the server\n\nm              \tthe module\nlong-module-name-here\ta\ttabbed comment\n"
	want := []ModuleInfo{{"m", "the module"}, {"long-module-name-here", "a\ttabbed comment"}}
	for _, tt := range []struct {
		name    string
		input   string
		version int
		ok      bool
	}{
		{"terminated", listing + "@RSYNCD: EXIT\n", 32, true},
		{"old daemon hangs up", listing, 24, true},
		{"cut short", listing, 25, false},
		{"refused", "@ERROR: nope\n", 32, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadModuleList(strings.NewReader(tt.input), tt.version)
			if !tt.ok {
				if err == nil || errors.Is(err, io.EOF) {
					t.Errorf("error = %v, want a failure", err)
				}
				return
			}
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("ReadModuleList = %q, %v; want %q", got, err, want)
			}
		})
	}
}
