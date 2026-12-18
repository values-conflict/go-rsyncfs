package rsyncfs

// Port of the upstream testsuite test relative-source-ancestor_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: the confined path walk for a source argument refused symbolic links which it should follow -- the directory the operator named through a link, whether the link is the last component or an ancestor -- while it must still refuse one which leads out of the confining root.
//
// Our implementation: the module is the confining root, and the Server resolves the links on the way to a requested path within it (resolve, paths.go).  Upstream's other cases concern a local sender's command line (--relative, --files-from, --remove-source-files, absolute paths, and who owns a link), none of which a read-only module serving an fs.FS has.
//
// Oracle: asked for outright, so that the Client's own link handling plays no part, a directory or file reached through a link to a directory inside the module is served, whether the link is an ancestor or the directory itself; a link which leads out of the module serves nothing.

import (
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"
	"testing/synctest"
)

func TestUpstream_RelativeSourceAncestor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := func(target string) *fstest.MapFile {
			return &fstest.MapFile{Mode: fs.ModeSymlink | 0o777, Data: []byte(target)}
		}
		s, err := NewServer(&ServerModule{Name: "mod", FS: fstest.MapFS{
			"real/My_Documents/marker": &fstest.MapFile{Data: []byte("source contents\n")},
			"relative-home":            link("real"),
			"outside-link":             link("../outside"),
			"ancestor-link":            link(".."),
		}})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		dial, _ := dialServer(t, s)
		c := &Client{Module: "mod", Dial: dial}

		for _, tt := range []struct {
			q    query
			want []string
		}{
			{query{path: "relative-home/My_Documents", contents: true}, []string{".", "marker"}},
			{query{path: "relative-home/My_Documents/marker"}, []string{"marker"}},
			{query{path: "relative-home", contents: true}, []string{".", "My_Documents"}},
			{query{path: "outside-link", contents: true}, nil},
			{query{path: "outside-link/marker"}, nil},
			{query{path: "ancestor-link", contents: true}, nil},
		} {
			entries, _, err := c.list(tt.q)
			if err != nil {
				t.Errorf("list(%+v): %v", tt.q, err)
				continue
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Name)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("list(%+v) = %q, want %q", tt.q, got, tt.want)
			}
		}
	})
}
