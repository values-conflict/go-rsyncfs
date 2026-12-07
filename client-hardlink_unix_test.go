//go:build unix

package rsyncfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// linkTree makes the directories a/ and b/ under a new temporary directory, holding "one", "two" and "three" (names of one file), and "solo" (a file with no other name), and returns the directory.
func linkTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for _, dir := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"a/one": "linked", "a/solo": "alone"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a/two", "b/three"} {
		if err := os.Link(filepath.Join(src, "a/one"), filepath.Join(src, name)); err != nil {
			t.Skipf("link: %v", err)
		}
	}
	return src
}

// checkLinkReport checks that the entries c reports for [linkTree] say which names are one file, as far as a daemon at the given protocol version can.  From protocol 30 a daemon only flags the files which have other names, and below that it gives device and inode numbers (for every regular file below 28, and for linked ones in 28 and 29).
func checkLinkReport(t *testing.T, c *Client, version int) {
	t.Helper()
	entry := func(name string) *protocol.FlistEntry {
		t.Helper()
		info, err := fs.Stat(c, name)
		if err != nil {
			t.Fatalf("Stat(%q): %v", name, err)
		}
		e, _ := info.Sys().(*protocol.FlistEntry)
		if e == nil {
			t.Fatalf("Stat(%q).Sys() = %T, want *protocol.FlistEntry", name, info.Sys())
		}
		return e
	}
	linked, solo := []string{"a/one", "a/two", "b/three"}, "a/solo"

	if version >= 30 {
		for _, name := range linked {
			if !entry(name).Hlinked {
				t.Errorf("%s is not reported as a hard link", name)
			}
		}
		if entry(solo).Hlinked {
			t.Errorf("%s is reported as a hard link", solo)
		}
		// the same flags within one listing
		entries, err := c.ReadDir("a")
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range entries {
			info, err := d.Info()
			if err != nil {
				t.Fatal(err)
			}
			if got, want := info.Sys().(*protocol.FlistEntry).Hlinked, d.Name() != "solo"; got != want {
				t.Errorf("a/%s: Hlinked = %t, want %t", d.Name(), got, want)
			}
		}
		return
	}

	first := entry(linked[0])
	if first.Ino == 0 {
		t.Fatalf("%s has no inode number", linked[0])
	}
	for _, name := range linked[1:] {
		if e := entry(name); e.Dev != first.Dev || e.Ino != first.Ino {
			t.Errorf("%s is %d:%d, want the %d:%d of %s", name, e.Dev, e.Ino, first.Dev, first.Ino, linked[0])
		}
	}
	switch s := entry(solo); {
	case version < 28 && (s.Ino == 0 || s.Ino == first.Ino && s.Dev == first.Dev):
		t.Errorf("%s is %d:%d, want a number of its own", solo, s.Dev, s.Ino)
	case version >= 28 && s.Ino != 0:
		t.Errorf("%s is %d:%d, want none for a file with one name", solo, s.Dev, s.Ino)
	}
}

// TestClientHardLinks reads a [Server] over a directory with hard links through a [Client], at each protocol version.
func TestClientHardLinks(t *testing.T) {
	src := linkTree(t)
	server, err := NewServer(&ServerModule{Name: "m", FS: os.DirFS(src)})
	if err != nil {
		t.Fatal(err)
	}
	for version := protocol.MinProtocolVersion; version <= protocol.CurrentProtocolVersion; version++ {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dial, _ := dialServer(t, server)
				checkLinkReport(t, &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial}, version)
			})
		})
	}
}
