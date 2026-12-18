package rsyncfs

// Port of the upstream testsuite test secure-relpath-validation_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: the check at the front of secure_relative_open() refused "../foo" and "foo/../bar" but not a bare "..", "subdir/..", or other names with a ".." among the components once split at the slashes.  Where the kernel confines a name (RESOLVE_BENEATH) that does not matter, and where it does not (a descent by components with O_NOFOLLOW, on the platforms without) it let a name climb out.  The helper in the test feeds each such name in and wants EINVAL, the answer of the check and not of the kernel.
//
// Our implementation: a path argument reaches the filesystem by way of two doors, and each has its own check.  sourceArgs (server-paths.go) cleans an argument against "/" before anything else, so a ".." can only take it to the root of the module; and resolve (paths.go) takes only what fs.ValidPath accepts, which has no ".." (nor "." among others, nor an empty or doubled element, nor a leading slash) and refuses the rest as invalid before it looks at the filesystem.
//
// Oracle: every name the upstream helper tries, and the ones around them, is refused by resolve as invalid, and the arguments which hold the same ".." come out of sourceArgs inside the module, with the ".." gone.

import (
	"errors"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"
)

func TestUpstream_SecureRelpathValidation(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{"sub/file": {Data: []byte("x")}, "top": {Data: []byte("y")}}

	for _, name := range []string{
		"..", "../foo", "foo/../bar", "sub/..", "sub/../..", "a/b/../../..", "./..", "../..", "sub/../sub/file",
		"/abs", "/", "", ".//sub", "sub//file", "sub/./file", "sub/", "./sub",
	} {
		if got, _, err := resolve(fsys, name, true); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("resolve(%q) = %q, %v; want it refused as invalid", name, got, err)
		}
	}

	for _, tt := range []struct {
		arg  string
		want sourceArg
	}{
		{"mod/..", sourceArg{".", true}},
		{"mod/sub/..", sourceArg{".", true}},
		{"mod/../..", sourceArg{".", true}},
		{"mod/sub/../../..", sourceArg{".", true}},
		{"mod/../../etc/passwd", sourceArg{"etc/passwd", false}},
		{"mod/sub/../top", sourceArg{"top", false}},
		{"mod//..//..", sourceArg{".", true}},
		{"../../etc/passwd", sourceArg{"etc/passwd", false}},
		{"/etc/passwd", sourceArg{"etc/passwd", false}},
	} {
		got := sourceArgs([]string{tt.arg}, "mod", false)
		if !slices.Equal(got, []sourceArg{tt.want}) {
			t.Errorf("sourceArgs(%q) = %+v, want %+v", tt.arg, got, tt.want)
		}
		for _, s := range got {
			if !fs.ValidPath(s.pattern) {
				t.Errorf("sourceArgs(%q) gave %q, which is not a path inside the module", tt.arg, s.pattern)
			}
		}
	}
}
