package rsyncfs

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

// TestResolveStaysInside checks that nothing a client asks for may lead out of the module, whatever the filesystem would do with the link, since paths come from the client.
func TestResolveStaysInside(t *testing.T) {
	link := func(target string) *fstest.MapFile {
		return &fstest.MapFile{Mode: fs.ModeSymlink | 0o777, Data: []byte(target)}
	}
	fsys := fstest.MapFS{
		"dir/file": {Data: []byte("x")},
		"in":       link("dir"),
		"dir/back": link("../dir/file"),
		"absolute": link("/etc"),
		"up":       link(".."),
		"sneaky":   link("dir/../../elsewhere"),
		"loop":     link("loop"),
		// links which climb as far as the directories above them allow: to a sibling, to the root, and one past it
		"x/sib/file":  {Data: []byte("x")},
		"x/y/z/climb": link("../../sib/file"),
		"x/y/z/root":  link("../../.."),
		"x/y/z/past":  link("../../../.."),
	}
	for name, want := range map[string]string{
		"dir/file":    "dir/file",
		"in/file":     "dir/file",
		"in/back":     "dir/file",
		"in":          "dir",
		".":           ".",
		"dir/back":    "dir/file",
		"in/back/../": "",
		"x/y/z/climb": "x/sib/file",
		"x/y/z/root":  ".",
	} {
		got, _, err := resolve(fsys, name, true)
		if want == "" {
			if err == nil {
				t.Errorf("resolve(%q) = %q, want an error", name, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("resolve(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"absolute", "absolute/passwd", "up", "up/x", "sneaky", "loop", "loop/x", "x/y/z/past", "x/y/z/past/etc"} {
		if got, _, err := resolve(fsys, name, true); err == nil {
			t.Errorf("resolve(%q) = %q, want a refusal", name, got)
		}
	}
	if _, _, err := resolve(fsys, "up", true); !errors.Is(err, errOutsideModule) {
		t.Errorf("resolve(up) error = %v, want %v", err, errOutsideModule)
	}
	// without following, a final link is simply itself
	if got, _, err := resolve(fsys, "absolute", false); err != nil || got != "absolute" {
		t.Errorf("resolve(absolute, false) = %q, %v", got, err)
	}
}
