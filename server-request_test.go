package rsyncfs

import (
	"slices"
	"testing"
)

// TestRequestParse checks which of a client's arguments the Server takes as they are, which it reads something from, and which it refuses by name.
func TestRequestParse(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		args        []string
		unsupported []string
		check       func(t *testing.T, r *request)
	}{
		{
			name: "a plain pull",
			args: []string{"--server", "--sender", "-logDtpre.iLsfxCIvu", ".", "mod/dir"},
			check: func(t *testing.T, r *request) {
				if !r.sender || !r.links || !r.devices || !r.uid || !r.gid || !r.recurse || r.clientInfo != ".iLsfxCIvu" {
					t.Errorf("request = %+v", r)
				}
				if !slices.Equal(r.paths, []string{"mod/dir"}) {
					t.Errorf("paths = %q", r.paths)
				}
			},
		},
		{
			name: "options which only concern the client",
			args: []string{"--server", "--sender", "-vvvtp", "--partial", "--timeout=20", "--bwlimit=100", "--list-only", "--safe-links", "--delete-during", ".", "mod/"},
		},
		{
			name: "a value in the next argument is not a path",
			args: []string{"--server", "--sender", "-r", "--backup-dir", "bak", "--suffix=~", ".", "mod/"},
			check: func(t *testing.T, r *request) {
				if !slices.Equal(r.paths, []string{"mod/"}) {
					t.Errorf("paths = %q, want the module only", r.paths)
				}
			},
		},
		{
			name: "a block size is the generator's",
			args: []string{"--server", "--sender", "-r", "-B2048", ".", "mod/"},
		},
		{
			name: "everything after the dot is a path, whatever it looks like",
			args: []string{"--server", "--sender", "-r", ".", "mod/--delete", "mod/-z", "mod/."},
			check: func(t *testing.T, r *request) {
				if len(r.paths) != 3 {
					t.Errorf("paths = %q", r.paths)
				}
			},
		},
		{name: "compression", args: []string{"--server", "--sender", "-rz", ".", "mod/"}, unsupported: []string{"-z (compression)"}},
		{name: "a named compressor", args: []string{"--server", "--sender", "--new-compress", ".", "mod/"}, unsupported: []string{"--new-compress (compression)"}},
		{name: "filter rules", args: []string{"--server", "--sender", "-r", "--exclude=x", ".", "mod/"}, unsupported: []string{"--exclude=x"}},
		{name: "relative paths", args: []string{"--server", "--sender", "-rR", ".", "mod/"}, unsupported: []string{"-R"}},
		{name: "a checksum", args: []string{"--server", "--sender", "-rc", ".", "mod/"}, unsupported: []string{"-c"}},
		{name: "a bare word before the dot", args: []string{"--server", "--sender", "stray", ".", "mod/"}, unsupported: []string{"stray"}},
		{name: "a bad checksum seed", args: []string{"--server", "--sender", "--checksum-seed=x", ".", "mod/"}, unsupported: []string{"--checksum-seed=x"}},
		{
			name:        "several refusals are all named",
			args:        []string{"--server", "--sender", "-rzc", "--append", ".", "mod/"},
			unsupported: []string{"-z (compression)", "-c", "--append"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var r request
			r.parse(tt.args)
			if !slices.Equal(r.unsupported, tt.unsupported) {
				t.Errorf("unsupported = %q, want %q", r.unsupported, tt.unsupported)
			}
			if tt.check != nil {
				tt.check(t, &r)
			}
		})
	}
}
