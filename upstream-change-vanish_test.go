package rsyncfs

// Port of the upstream testsuite test change-vanish_test.py (upstream rsync @ 41bbd895, "Prepare rsync 3.5.2").
// https://github.com/RsyncProject/rsync/pull/1141
//
// What the upstream test catches: a source file which is deleted between the building of the file list and the sending of its data.  rsync's documented behaviour is to say that the file has vanished and carry on, not to abort the run, and to exit with its own status (24) once everything else has gone through.  The test paces the transfer with a bandwidth limit to make the window wide.
//
// Our implementation: sendFile (server-send.go) tells the client of a file it cannot open with MSG_NO_SEND (from protocol 30), a message in the log (a warning for a file which is not there, and an error for any other reason), and the I/O error bits, as upstream's send_files does, and goes on with the next selector.  A file which is merely not there is IOERR_VANISHED, which clients report as a warning, and any other reason for failing to open it IOERR_GENERAL.
//
// Oracle: a module whose filesystem lists a file and then cannot open it is pulled with every real client.  The file is not created, the files on either side of it in the list are, and the client is told in words naming the file why it is not.  The exit status is what upstream's daemon gives each protocol: 24 (some files vanished) from protocol 30, where the I/O error bits can follow the transfer; 0 for 28 and 29, which have no word for a warning and so are sent the message as plain information; and 23 below 28, where upstream's daemon says it as an error.

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// vanishingFS lists a file which it then cannot open, as one deleted after the file list was built.
type vanishingFS struct {
	fs.FS
	name string
}

func (v vanishingFS) Open(name string) (fs.File, error) {
	if name == v.name {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return v.FS.Open(name)
}

// ReadDir lists what the directory held when the file list was built.
func (v vanishingFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(v.FS, name) }

func TestUpstream_ChangeVanish(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{"before": []byte("first"), "gone": []byte("deleted meanwhile"), "later": []byte("second")}, time.Unix(1e9, 0))
	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			out, err := runClient(t, peer, []string{"-a", moduleURL(""), dest + "/"}, serveDirEnv+"="+src, serveVanishEnv+"=gone")
			if strings.Contains(out, serveErrorPrefix) {
				t.Errorf("the server failed:\n%s", out)
			}
			version := peer.protocol
			if version == 0 {
				version, _ = daemonProtoVersionFor(t, peer.bin)
			}
			want := 0
			switch {
			case version >= 30:
				want = 24
			case version < 28:
				want = 23
			}
			if got := exitCode(err); got != want {
				t.Errorf("the client (protocol %d) exited %d, want %d:\n%s", version, got, want, out)
			}
			if !strings.Contains(out, `"gone"`) {
				t.Errorf("the client was not told which file it was:\n%s", out)
			}
			for name, want := range map[string]string{"before": "first", "later": "second"} {
				if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v; the transfer should have carried on past the vanished file", name, got, err)
				}
			}
			if _, err := os.Stat(filepath.Join(dest, "gone")); err == nil {
				t.Errorf("the vanished file was created")
			}
		})
	}
}
