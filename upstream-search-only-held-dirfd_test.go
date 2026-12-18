package rsyncfs

// Port of the upstream testsuite test search-only-held-dirfd_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: the confined path resolver, which holds a descriptor for each directory on the way to a file, opened them for reading, so that reaching a known file beneath a searchable but unreadable directory failed where plain path lookup succeeds.
//
// Our implementation: the Server reaches names through its module's fs.FS, and must ask no more of the directories above a requested name than looking it up does: no listing of a parent in order to serve its child.  How much looking it up asks is up to the fs.FS: os.DirFS needs only search permission, while Go's os.Root opens each intermediate directory for reading.  The upstream test's receiving cases (writing beneath search-only destinations) have no counterpart, as nothing here receives.
//
// Oracle: below a mode 0111 directory a known file is served, a readable directory is listed and its file served, and the 0111 directory itself, which cannot be enumerated, is an error rather than an empty success.

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestUpstream_SearchOnlyHeldDirfd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := t.TempDir()
		writeFiles(t, src, map[string][]byte{
			"xonly/exact":           []byte("known file beneath search-only parent\n"),
			"xonly/readable/nested": []byte("enumerated below search-only ancestor\n"),
		}, time.Unix(1e9, 0))
		xonly := filepath.Join(src, "xonly")
		if err := os.Chmod(xonly, 0o111); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(xonly, 0o755) })
		if _, err := os.ReadDir(xonly); err == nil {
			t.Skip("this user or filesystem does not enforce a search-only directory")
		}

		s, err := NewServer(&ServerModule{Name: "mod", FS: os.DirFS(src)})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		dial, _ := dialServer(t, s)
		c := &Client{Module: "mod", Dial: dial}

		for name, want := range map[string]string{
			"xonly/exact":           "known file beneath search-only parent\n",
			"xonly/readable/nested": "enumerated below search-only ancestor\n",
		} {
			if got, err := fs.ReadFile(c, name); err != nil || string(got) != want {
				t.Errorf("ReadFile(%q) = %q, %v; want %q", name, got, err, want)
			}
		}
		entries, err := c.ReadDir("xonly/readable")
		if got := entryNames(entries); err != nil || !slices.Equal(got, []string{"nested"}) {
			t.Errorf("ReadDir(xonly/readable) = %q, %v", got, err)
		}
		if entries, err := c.ReadDir("xonly"); err == nil {
			t.Errorf("ReadDir(xonly) listed %q from a directory which cannot be read", entryNames(entries))
		}
	})
}
