package rsyncfs

// Port of the upstream testsuite test transfer/vanished-source-directory.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// Upstream commit 1d812c88 ("sender: continue after a source directory disappears") made the sender's failure to go into a directory a failure of the one file wanted from it (sender.c, send_files, and change_pathname in flist.c).
//
// What the upstream test catches: a directory which files were listed under, and which is gone when the sender goes to send one of them.  The sender used to go on to the next selector without reading the sum struct which the receiver had sent for the file, so that the rest of the stream was read out of step.  It must read the sum struct, say `change_dir "<dir>" (in <module>) failed` as a transfer error with IOERR_GENERAL, send MSG_NO_SEND from protocol 30 (and nothing below it), and carry on with the files after it: the client exits with status 23 and has every file which was not in that directory.  Upstream arranges the loss with a local transfer whose receiver deletes the source directory (--delete-before and --delete-during), with and without -H, where a hard link whose leader was in the directory which is gone is sent from another one which is not.
//
// Our implementation: sendFile (server-send.go) finds a file which cannot be opened for not being there, and notSent asks sourceDirError whether the directory the file was listed under, which is the directory part of the argument which brought it in (the one upstream's change_pathname goes into), can still be entered.  When it cannot, the failure is `change_dir "<dir>" (in <module>) failed: <reason>`, an error with IOERR_GENERAL, and when it can, the file has only vanished (a warning with IOERR_VANISHED, which upstream-change-vanish_test.go pins).  Either way MSG_NO_SEND goes from protocol 30, and the Server goes on with the next selector.  Where upstream goes into a directory once, for the first file wanted from it, and calls a later file of that directory which goes after it a vanished one, the Server looks each time a file is not there, so that such a file is a failure of the directory instead.
//
// Oracle: a module whose filesystem loses the directory s2 once the first file is opened, and was listing it until then, is pulled with every real client, as the three sources s1/, s2/, and s3/ of one transfer with -aH (one source for the oldest client, which cannot name several rsync:// ones).  The client exits with status 23 at every protocol, its output holds `change_dir "s2" (in m) failed` with the reason and does not say that a file has vanished, every file of s1/ and s3/ arrives (a transfer which stalled or lost step would not get to the ones after s2/, and each client is bound to a deadline), and nothing of s2/ does.  One row has a pair of hard links inside s2/, to show that the stream stays in step.  A file which vanishes from s2/ while it is there is still only a vanished file, with the status of upstream-change-vanish_test.go: 24 from protocol 30, 0 for 28 and 29, and 23 below 28.  A Client at every protocol from 20 to 33 is told the same in memory, and from protocol 30 the I/O error bits are IOERR_GENERAL for the directory and IOERR_VANISHED for the file.
//
// Upstream legs with no counterpart: the deletes which make the directory go, and the promotion of a hard link from another directory when its leader's is gone, are the receiver's.  The Server never sees the members of a group connected, and answers each request as it would without -H, so a pair of links in the directory which is gone is only a check that nothing in the stream depends on them.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// departingFS loses a name once the file list has been built, which is when the first file is opened: from then on the file or directory called gone, and everything in it, can be neither opened nor described, as if it had been deleted meanwhile.  The list was made of what it held before.
type departingFS struct {
	fs.FS
	gone string
	left *atomic.Bool
}

func newDepartingFS(inner fs.FS, gone string) departingFS {
	return departingFS{FS: inner, gone: gone, left: new(atomic.Bool)}
}

// departed reports whether name is gone by now.
func (d departingFS) departed(name string) bool {
	return d.left.Load() && (name == d.gone || strings.HasPrefix(name, d.gone+"/"))
}

func (d departingFS) Open(name string) (fs.File, error) {
	f, err := d.FS.Open(name)
	if err != nil {
		return nil, err
	}
	// a file is only opened to be sent, which is after the list
	if info, err := f.Stat(); err == nil && !info.IsDir() {
		d.left.Store(true)
	}
	if d.departed(name) {
		_ = f.Close() // it is not going to be read
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	return f, nil
}

func (d departingFS) Stat(name string) (fs.FileInfo, error) {
	if d.departed(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: syscall.ENOENT}
	}
	return fs.Stat(d.FS, name)
}

func (d departingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if d.departed(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	return fs.ReadDir(d.FS, name)
}

// vanishedFileStatus is the exit status upstream's daemon gives a client speaking version for a file which vanished: 24 from protocol 30, where the I/O error bits can follow the transfer, 0 for 28 and 29, which have no word for a warning, and 23 below 28.
func vanishedFileStatus(version int) int {
	switch {
	case version >= 30:
		return 24
	case version < 28:
		return 23
	}
	return 0
}

func TestUpstream_VanishedSourceDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, gone, said, notSaid string
		ioError                   int
	}{
		{"directory", "s2", `change_dir "s2" (in m) failed`, "has vanished", protocol.IOERRGeneral},
		{"file", "s2/b", `file has vanished: "s2/b"`, "change_dir", protocol.IOERRVanished},
	} {
		for version := 20; version <= 33; version++ {
			t.Run(fmt.Sprintf("%s at protocol %d", tc.name, version), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					files := fstest.MapFS{"s1/a": {Data: []byte("a\n")}, "s2/b": {Data: []byte("b\n")}, "s3/c": {Data: []byte("c\n")}}
					s, err := NewServer(&ServerModule{Name: "m", FS: newDepartingFS(files, tc.gone)})
					if err != nil {
						t.Fatalf("NewServer: %v", err)
					}
					dial, record := dialServer(t, s)
					var logged []string
					c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial, LogSink: func(_ uint8, text string) { logged = append(logged, text) }}

					// by hand, to read on past the refusal to what the daemon says of the transfer
					sess, err := c.connect(query{path: "s2/b"})
					if err != nil {
						t.Fatalf("connect: %v", err)
					}
					defer sess.close()
					if _, _, err := sess.readList(query{path: "s2/b"}); err != nil {
						t.Fatalf("read file list: %v", err)
					}
					if _, err := newFile(sess, &fileInfo{}, "s2/b"); !errors.Is(err, errNotSent) {
						t.Fatalf("request = %v; want the daemon's refusal to send the file", err)
					} else if said := err.Error() + "\n" + strings.Join(logged, ""); !strings.Contains(said, tc.said) || strings.Contains(said, tc.notSaid) {
						t.Errorf("the daemon said %q, want it to say %q and not %q", said, tc.said, tc.notSaid)
					}
					// below protocol 30 the refusal is the end of the phase, which is all of it that there is to read, and the bits are not sent after the list
					if version >= 30 {
						if err := sess.finish(); err != nil {
							t.Fatalf("finish: %v", err)
						}
						if got := int(sess.mr.IOError()) & protocol.IOERRValidMask; got != tc.ioError {
							t.Errorf("the daemon reported I/O error bits %#x, want %#x", got, tc.ioError)
						}
					}
					sess.close()
					for _, err := range record.results(t) {
						if err != nil && !hungUp(err) {
							t.Errorf("server: %v", err)
						}
					}
				})
			})
		}
	}
}

// goneRow is one pull of the module of [goneFixture].
type goneRow struct {
	name    string
	sources []string // the directories pulled, each as a source with a trailing slash
	linked  bool     // s2 has a pair of hard links in it
	gone    string   // what is gone by the time the first file is opened
	lost    []string // the names which cannot arrive
	said    string   // what the client's output must hold
	notSaid string   // and must not
	status  func(version int) int
	cannot  []string // clients which cannot make the request at all
}

// goneFiles are the files of each directory of the module, named so that those of s2 come before those of s3, and after them too.
var goneFiles = map[string][]string{"s1": {"a1", "a2"}, "s2": {"b1", "b2", "d1", "d2"}, "s3": {"c1", "c2"}}

// goneFixture makes the module: three directories of files whose content says where they are, with d2 a hard link to d1 when linked.
func goneFixture(t *testing.T, linked bool) string {
	t.Helper()
	src := t.TempDir()
	files := map[string][]byte{}
	for dir, names := range goneFiles {
		for _, name := range names {
			if !linked || name != "d2" {
				files[dir+"/"+name] = []byte(name + " of " + dir + "\n")
			}
		}
	}
	writeFiles(t, src, files, time.Unix(1e9, 0))
	if linked {
		if err := os.Link(filepath.Join(src, "s2/d1"), filepath.Join(src, "s2/d2")); err != nil {
			t.Skipf("link: %v", err)
		}
	}
	return src
}

func TestUpstream_VanishedSourceDirectory_RealClients(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	changeDir := `change_dir "s2" (in m) failed: no such file or directory`
	always := func(status int) func(int) int { return func(int) int { return status } }
	three := []string{"s1", "s2", "s3"}
	old := []string{"rsync_2.6.0"} // cannot name several rsync:// sources
	rows := []goneRow{
		{name: "three sources", sources: three, gone: "s2", lost: goneFiles["s2"], said: changeDir, notSaid: "has vanished", status: always(23), cannot: old},
		{name: "three sources with a pair of hard links", sources: three, linked: true, gone: "s2", lost: goneFiles["s2"], said: changeDir, notSaid: "has vanished", status: always(23), cannot: old},
		{name: "one source", sources: []string{"s2"}, gone: "s2", lost: goneFiles["s2"], said: changeDir, notSaid: "has vanished", status: always(23)},
		{name: "a file gone from a directory which is there", sources: three, gone: "s2/b1", lost: []string{"b1"}, said: `file has vanished: "s2/b1"`, notSaid: "change_dir", status: vanishedFileStatus, cannot: old},
	}
	peers := rsyncPeers(t)
	for _, row := range rows {
		src := goneFixture(t, row.linked)
		t.Run(row.name, func(t *testing.T) {
			for _, peer := range peers {
				if slices.Contains(row.cannot, peer.name) {
					continue
				}
				t.Run(peer.name, func(t *testing.T) {
					t.Parallel()
					version := peer.protocol
					if version == 0 {
						version, _ = daemonProtoVersionFor(t, peer.bin)
					}
					dest := t.TempDir()
					args := []string{"-aH"}
					for _, dir := range row.sources {
						args = append(args, moduleURL(dir+"/"))
					}
					out, err := runClient(t, peer, append(args, dest+"/"), serveDirEnv+"="+src, serveGoneEnv+"="+row.gone)
					if strings.Contains(out, serveErrorPrefix) {
						t.Errorf("the server failed:\n%s", out)
					}
					if got, want := exitCode(err), row.status(version); got != want {
						t.Errorf("the client (protocol %d) exited %d, want %d:\n%s", version, got, want, out)
					}
					// the reason is in the words of Go, which are not those of C
					if said := strings.ToLower(out); !strings.Contains(said, row.said) || strings.Contains(said, row.notSaid) {
						t.Errorf("the client was told, want %q and not %q:\n%s", row.said, row.notSaid, out)
					}

					// every file which did not depend on what is gone arrives, and nothing else
					var want []string
					for _, dir := range row.sources {
						for _, name := range goneFiles[dir] {
							if !slices.Contains(row.lost, name) {
								want = append(want, name)
								if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != name+" of "+dir+"\n" {
									t.Errorf("%s = %q, %v; the transfer should have carried on past the files it could not send", name, got, err)
								}
							}
						}
					}
					slices.Sort(want)
					var got []string
					entries, err := os.ReadDir(dest)
					if err != nil {
						t.Fatalf("read dest: %v", err)
					}
					for _, e := range entries {
						got = append(got, e.Name())
					}
					if !slices.Equal(got, want) {
						t.Errorf("the destination holds %q, want %q", got, want)
					}
				})
			}
		})
	}
}
