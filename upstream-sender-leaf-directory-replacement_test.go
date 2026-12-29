package rsyncfs

// Port of the upstream testsuite test path/sender-leaf-directory-replacement.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// Upstream commit 32b29252 gave the sender's open of a file the check which the test pins (sender.c, where an opened descriptor which is a directory becomes an EISDIR failure).
//
// What the upstream test catches: a regular file which is a directory by the time the sender opens it.  An interposed openat hands the sender a directory in place of the file called "data", once a readable one and once one which can only be searched (mode 0111).  The sender must treat that as an open failure and not as a file to read: it says "send_files failed to open", the client exits with status 23, no file is created for "data" at the destination, and the next file ("later") still arrives intact.  The second leg fails the open itself, with EACCES, where the first fails the check after it.
//
// Our implementation: openRegular (server-send.go) requires that what it opened still describes itself as a regular file, so a directory is an open failure ("no longer a regular file"), and notSent tells the client in upstream's words ("send_files failed to open", with the reason), sets IOERR_GENERAL, sends MSG_NO_SEND from protocol 30, and goes on with the next selector.  A file whose open is refused is the same failure with the filesystem's reason, which is also the EACCES leg of the upstream test daemon/copy-links-open-error.py: a file whose open fails with permission denied gives exit status 23 with the reason in the message and nothing created.  Its ENOENT leg is a vanished file, which upstream-change-vanish_test.go pins, and the test needs -L upstream, which our Server refuses, so only the mapping of the status is ours.
//
// Oracle: a module whose filesystem lists "data" as a regular file and then opens it as a directory, or refuses it with EACCES, is read by a Client at every protocol from 20 to 33 and pulled whole by every real client.  The Client's read of "data" fails with the not-sent error, whose message holds the daemon's "send_files failed to open" and (for EACCES) the reason, and the file after it reads.  Every real client exits with status 23, has the message in its output, creates no "data", and has "later" with the content it had.  The reason is compared without regard to case, since Go says "permission denied" where C says "Permission denied".
//
// Upstream legs with no counterpart: the shim which makes a file a directory is an LD_PRELOAD of openat, and there is none here; the filesystem hands back a directory from its Open, and a search-only directory is the EACCES it gives, so that the test does not depend on the user being unable to open a mode 0111 directory.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// unopenableFS lists a regular file which it then cannot open as one: its Open hands back a directory, as for a file replaced by one since the file list was built, or fails with err.  What describes the file still says it is a regular one.
type unopenableFS struct {
	fs.FS
	name string
	err  error // nil means the file has become a directory
}

func (u unopenableFS) Open(name string) (fs.File, error) {
	switch {
	case name != u.name:
		return u.FS.Open(name)
	case u.err != nil:
		return nil, &fs.PathError{Op: "open", Path: name, Err: u.err}
	}
	return u.FS.Open(".")
}

// Stat and ReadDir are what the file list is built from, in which the file is still the one it was.
func (u unopenableFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(u.FS, name) }

func (u unopenableFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(u.FS, name) }

// unopenableFromSpec makes the filesystem which [serveOpenEnv] describes: "name:dir" for a file which opens as a directory, and "name:eacces" for one whose open is refused.
func unopenableFromSpec(inner fs.FS, spec string) (fs.FS, error) {
	name, kind, _ := strings.Cut(spec, ":")
	switch kind {
	case "dir":
		return unopenableFS{FS: inner, name: name}, nil
	case "eacces":
		return unopenableFS{FS: inner, name: name, err: syscall.EACCES}, nil
	}
	return nil, fmt.Errorf("unknown %s %q", serveOpenEnv, spec)
}

// leafReplacements are the ways in which "data" cannot be opened, and what the daemon's message must hold of each (in lower case), which is the failure to open and, where the filesystem's own words are the point, its reason.
var leafReplacements = []struct {
	name, spec string
	wants      []string
}{
	{"replaced by a directory", "data:dir", []string{`send_files failed to open "data" (in m)`}},
	{"refused with permission denied", "data:eacces", []string{`send_files failed to open "data" (in m)`, "permission denied"}},
}

func TestUpstream_SenderLeafDirectoryReplacement(t *testing.T) {
	for _, tc := range leafReplacements {
		for version := 20; version <= 33; version++ {
			t.Run(fmt.Sprintf("%s at protocol %d", tc.name, version), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					files := fstest.MapFS{"data": {Data: []byte("original file\n")}, "later": {Data: []byte("later file\n")}}
					fsys, err := unopenableFromSpec(files, tc.spec)
					if err != nil {
						t.Fatal(err)
					}
					s, err := NewServer(&ServerModule{Name: "m", FS: fsys})
					if err != nil {
						t.Fatalf("NewServer: %v", err)
					}
					dial, record := dialServer(t, s)
					c := &Client{Module: "m", Greeting: protocol.Greeting{Version: version}, Dial: dial}

					got, err := fs.ReadFile(c, "data")
					if !errors.Is(err, errNotSent) {
						t.Fatalf("ReadFile(data) = %q, %v; want the daemon's refusal to send it", got, err)
					}
					for _, want := range tc.wants {
						if said := strings.ToLower(err.Error()); !strings.Contains(said, want) {
							t.Errorf("the daemon said %q, want it to hold %q", said, want)
						}
					}
					for _, err := range record.results(t) {
						if err != nil && !hungUp(err) {
							t.Errorf("server: %v", err)
						}
					}
					if got, err := fs.ReadFile(c, "later"); err != nil || string(got) != "later file\n" {
						t.Errorf("ReadFile(later) = %q, %v", got, err)
					}
				})
			})
		}
	}
}

func TestUpstream_SenderLeafDirectoryReplacement_RealClients(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"data": []byte("original file\n"), "later": []byte("later file\n")}, time.Unix(1e9, 0))
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range leafReplacements {
				t.Run(tc.name, func(t *testing.T) {
					dest := t.TempDir()
					out, err := runClient(t, peer, []string{"-a", moduleURL(""), dest + "/"}, serveDirEnv+"="+src, serveOpenEnv+"="+tc.spec)
					if strings.Contains(out, serveErrorPrefix) {
						t.Errorf("the server failed:\n%s", out)
					}
					if got := exitCode(err); got != 23 {
						t.Errorf("the client exited %d, want 23:\n%s", got, out)
					}
					for _, want := range tc.wants {
						if !strings.Contains(strings.ToLower(out), want) {
							t.Errorf("the client was not told %q:\n%s", want, out)
						}
					}
					if got, err := os.ReadFile(filepath.Join(dest, "later")); err != nil || string(got) != "later file\n" {
						t.Errorf("later = %q, %v; the transfer should have carried on past the file it could not open", got, err)
					}
					if _, err := os.Stat(filepath.Join(dest, "data")); err == nil {
						t.Errorf("a file was created for the one which could not be opened")
					}
				})
			}
		})
	}
}
