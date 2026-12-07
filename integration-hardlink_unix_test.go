//go:build unix

package rsyncfs

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// TestIntegration_FlistHardlinks reads the file list of a real daemon which was asked to report hard links, compares it with the directory it serves, and checks that [protocol.FlistWriter] writes the same bytes the daemon did.
func TestIntegration_FlistHardlinks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	old, older := time.Unix(1e9, 0), time.Unix(9e8, 0)
	writeFiles(t, src, map[string][]byte{"a": []byte("linked"), "d": []byte("alike")}, old)
	writeFiles(t, src, map[string][]byte{"b": []byte("between")}, older)
	if err := os.Chmod(filepath.Join(src, "b"), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := os.Symlink("a", filepath.Join(src, "l")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	groups := [][2]string{{"a", "c"}, {"l", "m"}, {"a", "n"}}
	for _, g := range groups {
		if err := os.Link(filepath.Join(src, g[0]), filepath.Join(src, g[1])); err != nil {
			t.Skipf("link: %v", err)
		}
	}
	config := writeDaemonConfig(t, src)

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			dial := socketDaemon(t, peer.bin, config)
			c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: func(module string) (io.ReadWriteCloser, error) {
				conn, err := dial(module)
				if err != nil {
					return nil, err
				}
				return askChecksums{conn}, nil
			}}
			s, err := c.connect(query{path: ".", contents: true})
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer s.close()

			var wire bytes.Buffer
			fr := protocol.NewFlistReader(io.TeeReader(s.in, &wire), s.version, s.varintFlist)
			fr.SetAlwaysChecksum(true)
			entries := map[string]*protocol.FlistEntry{}
			var sent []*protocol.FlistEntry
			for {
				e, err := fr.ReadEntry()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("read file list: %v", s.mr.WithXferDiags(err))
				}
				entries[e.Name] = e
				sent = append(sent, e)
			}

			var again bytes.Buffer
			fw := protocol.NewFlistWriter(&again, s.version, s.varintFlist)
			fw.SetAlwaysChecksum(true)
			for _, e := range sent {
				// say what the daemon's filesystem told it: which entries have other links, and which are the same file
				w := *e
				switch {
				case w.Hlinked:
					w.Nlink, w.Ino = 2, int64(w.HlinkNdx)+1
				case s.version >= 28 && w.Ino != 0:
					w.Nlink = 2
				}
				if err := fw.WriteEntry(&w); err != nil {
					t.Fatalf("write %q: %v", w.Name, err)
				}
			}
			if err := fw.WriteEndMarker(fr.IOError()); err != nil {
				t.Fatalf("write end marker: %v", err)
			}
			// 2.6.0 also flags "same device numbers" on entries which have none, where no reader looks at it (v2.6.0 flist.c, `flags |= SAME_RDEV;`)
			if peer.name != "rsync_2.6.0" && !bytes.Equal(again.Bytes(), wire.Bytes()) {
				t.Errorf("our writer gives:\n% x\nthe daemon sent:\n% x", again.Bytes(), wire.Bytes())
			}

			for _, name := range []string{"a", "b", "c", "d", "l", "m", "n"} {
				e := entries[name]
				if e == nil {
					t.Fatalf("%q is missing from the list", name)
				}
				info, err := os.Lstat(filepath.Join(src, name))
				if err != nil {
					t.Fatalf("lstat: %v", err)
				}
				stat := info.Sys().(*syscall.Stat_t)
				if e.Mode != uint32(stat.Mode) || e.Size != info.Size() || e.Mtime != info.ModTime().Unix() || e.UID != int32(stat.Uid) || e.GID != int32(stat.Gid) {
					t.Errorf("%q = mode %#o size %d mtime %d owner %d:%d; want %#o %d %d %d:%d", name, e.Mode, e.Size, e.Mtime, e.UID, e.GID, stat.Mode, info.Size(), info.ModTime().Unix(), stat.Uid, stat.Gid)
				}
				if info.Mode()&os.ModeSymlink != 0 && e.LinkTarget != "a" {
					t.Errorf("%q target = %q, want %q", name, e.LinkTarget, "a")
				}
				if info.Mode().IsRegular() {
					data, err := os.ReadFile(filepath.Join(src, name))
					if err != nil {
						t.Fatalf("read: %v", err)
					}
					// the whole-file checksum of -c is a plain digest from protocol 30 on
					if want := protocol.FileChecksum(data, s.checksum, s.version, 0); s.version >= 30 && !bytes.Equal(e.Checksum, want) {
						t.Errorf("%q checksum = %x, want %x", name, e.Checksum, want)
					}
				}
			}

			// protocol 30 and later name the group; before that the receiver matches up devices and inodes
			if s.version >= 30 {
				for _, g := range groups {
					x, y := entries[g[0]], entries[g[1]]
					if !x.Hlinked || !y.Hlinked || x.HlinkNdx != y.HlinkNdx {
						t.Errorf("%q and %q are not reported as one group: %v/%d, %v/%d", g[0], g[1], x.Hlinked, x.HlinkNdx, y.Hlinked, y.HlinkNdx)
					}
				}
				if entries["b"].Hlinked || entries["a"].HlinkNdx == entries["l"].HlinkNdx {
					t.Errorf("unrelated entries share a group")
				}
			} else {
				carried := groups
				if s.version < 28 {
					carried = groups[:1] // only regular files carry them
				}
				for _, g := range carried {
					x, y := entries[g[0]], entries[g[1]]
					if x.Ino == 0 || x.Dev != y.Dev || x.Ino != y.Ino {
						t.Errorf("%q and %q: dev/ino %d/%d and %d/%d", g[0], g[1], x.Dev, x.Ino, y.Dev, y.Ino)
					}
				}
			}
		})
	}
}

// TestIntegration_ClientHardLinks reads hard links from a real daemon through a [Client].
func TestIntegration_ClientHardLinks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := linkTree(t)
	config := writeDaemonConfig(t, src)

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			version := peer.protocol
			if version == 0 {
				version, _ = daemonProtoVersionFor(t, peer.bin)
			}
			c := &Client{Module: testModule, Greeting: protocol.Greeting{Version: peer.protocol}, Dial: socketDaemon(t, peer.bin, config)}
			checkLinkReport(t, c, version)
		})
	}
}
