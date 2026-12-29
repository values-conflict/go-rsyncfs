package rsyncfs

// Port of the upstream testsuite test metadata/hard-links-open-error.py (upstream rsync @ d22a46ce, "Release 3.5.3").
//
// What the upstream test catches: a hard-link group whose first member the sender cannot open (a source of mode 000) must not leave the receiver waiting.  The receiver asks for the leader, is told that it will not come (MSG_NO_SEND from protocol 30), and has to carry on with the next member of the group as if that one were the leader (skip_hard_link in hlink.c), so that the files which do not depend on the failed one arrive, the members which were already at the destination are neither replaced nor split from each other, and the transfer ends with exit status 23 and not with a stall.  Upstream's transfers are local, and its legs differ in what the destination holds, in --update, and in whether the file list comes in pieces.
//
// Our implementation: the Server answers an open which fails with MSG_NO_SEND from protocol 30 on, and with nothing below it, and goes on to the next request (`sendFile` and `notSent` in `server-send.go`).  It never offers incremental recursion, so a client always has the whole list first.  The recovery itself is the client's.
//
// Oracle: there are two tests.  `TestUpstream_HardLinksOpenErrorNoSend` pins the rule at the wire: a hand-written generator at protocols 26, 29, 30, and 31 asks for a file which the module lists and cannot open, and then for another, and below protocol 30 the first answer it is sent is the one for the second file, while from 30 on it is a MSG_NO_SEND naming the first, and in every case the second file arrives whole and the connection ends cleanly.  `TestUpstream_HardLinksOpenError` pins it as a client lives it: the real 3.5.3 client, at its own protocol and at each older one, pulls from our Server and from a real daemon serving the same directory, in the arrangements which upstream has legs for (a destination which has the whole group, the leader alone, or nothing, with a member in a subdirectory; a newer member kept by --update; a later member with a basis of its own; and the members in other directories), and the two must give the same exit status, the same tree (contents, modes, times, and which names are one file), and no stall (each client is bound to a deadline).  The status of the real daemon has to be 23, and the file which does not depend on the unreadable one has to have arrived, so that two clients which fail alike are not mistaken for agreement, and the Server must not have failed itself behind the status of the client.  The messages are not compared, since each daemon words and counts its complaints its own way.  The second test is skipped for root, which can open a file of mode 000, and (as upstream's is) when this user can.
//
// Upstream legs with no counterpart: the ones which run with incremental recursion, its default, because our Server never offers it and a client which is offered it recovers in another way (it links the later members of a group to a basis of theirs only when the list comes in pieces), so each run here turns it off with --no-inc-recursive, for the real daemon too.  The clients of earlier releases are left out, since their receivers are what upstream fixed along with this test: on a failed open they stall, or ask for the next member of a group once the phases are over, which any daemon refuses as an invalid packet at the end of the run, and whether the client then exits with 23 or with 12 is a race.  The test `hard-links-redo` is another one, which rebuilds the files of a group with --append-verify, which the Server refuses.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// openErrorTimes are the times of the files in the scenarios (upstream's old_time, source_time, and newer_time), all before the year which [snapshot] stops recording times for.
var openErrorTimes = struct{ old, source, newer time.Time }{
	old:    time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
	source: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),
	newer:  time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC),
}

// the contents of the files in the scenarios
const (
	openErrorOld    = "older content\n"
	openErrorSource = "new content\n"
	openErrorNewer  = "newer local content\n"
	openErrorOther  = "unrelated file\n"
)

// openErrorFile is one file, under any number of names which are hard links to it.
type openErrorFile struct {
	data  string
	mtime time.Time
	names []string
}

// write makes the file under dir.
func (f openErrorFile) write(t *testing.T, dir string) {
	t.Helper()
	writeFiles(t, dir, map[string][]byte{f.names[0]: []byte(f.data)}, f.mtime)
	for _, name := range f.names[1:] {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Link(filepath.Join(dir, f.names[0]), filepath.Join(dir, name)); err != nil {
			t.Fatalf("link: %v", err)
		}
	}
}

// openErrorSourceDir makes a directory of a file called other and a group of hard links whose first name has mode 000, which only a user able to read anything could open.
func openErrorSourceDir(t *testing.T, group ...string) string {
	t.Helper()
	dir := t.TempDir()
	openErrorFile{openErrorOther, openErrorTimes.source, []string{"other"}}.write(t, dir)
	openErrorFile{openErrorSource, openErrorTimes.source, group}.write(t, dir)
	leader := filepath.Join(dir, group[0])
	if err := os.Chmod(leader, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(leader, 0o644) }) // so that the directory can be removed
	if f, err := os.Open(leader); err == nil {
		_ = f.Close()
		t.Skip("mode 000 does not prevent this user reading the source")
	}
	return dir
}

func TestUpstream_HardLinksOpenError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can open a mode 000 source file")
	}
	reference := rsyncBinPaths(t)[0]

	flat := openErrorSourceDir(t, "c1", "c2", "c3")
	subdirectory := openErrorSourceDir(t, "c1", "c2", "c3", "sub/c4")
	later := openErrorSourceDir(t, "c1", "c2", "c3", "c4")
	across := openErrorSourceDir(t, "a/f", "b/f", "c/f", "d/f")

	leader := openErrorFile{openErrorOld, openErrorTimes.old, []string{"c1"}}
	newer := openErrorFile{openErrorNewer, openErrorTimes.newer, []string{"c2"}}
	scenarios := []struct {
		name    string
		src     string
		options []string
		basis   []openErrorFile // what is at the destination
	}{
		{"existing group", flat, nil, []openErrorFile{{openErrorOld, openErrorTimes.old, []string{"c1", "c2", "c3"}}}},
		{"existing leader only", flat, nil, []openErrorFile{leader}},
		{"empty destination", subdirectory, nil, nil},
		{"newer member", flat, []string{"--update"}, []openErrorFile{leader, newer}},
		{"later member with a basis", later, []string{"--update", "--no-perms"}, []openErrorFile{leader, newer, {openErrorSource, openErrorTimes.source, []string{"c3"}}}},
		{"across directories", across, nil, []openErrorFile{{openErrorOld, openErrorTimes.old, []string{"a/f"}}}},
	}
	configs := map[string]string{}
	for _, s := range scenarios {
		configs[s.src] = writeDaemonConfig(t, s.src)
	}

	for _, peer := range rsyncPeers(t) {
		// every release before this one has the receiver which upstream fixed along with this test: on a failed open it stalls, or asks for the next member of a group once the phases are over, which any daemon refuses as an invalid packet at the end of the run, and whether the client then exits with 23 or with 12 is a race
		if peer.bin != reference {
			continue
		}
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			for _, s := range scenarios {
				t.Run(s.name, func(t *testing.T) {
					run := func(pull func(args ...string) (string, error)) (int, []string, string) {
						dest := t.TempDir()
						for _, f := range s.basis {
							f.write(t, dest)
						}
						// a real daemon would offer incremental recursion to a client which does not turn it off, which our Server never does, and the client recovers in another way for each (only when the list comes in pieces does it link a group's later members to a basis)
						args := slices.Concat([]string{"-aH", "--no-inc-recursive"}, s.options, []string{moduleURL(""), dest + "/"})
						out, err := pull(args...)
						return exitCode(err), snapshot(t, dest), out
					}
					wantCode, wantTree, wantOut := run(func(args ...string) (string, error) {
						return pullFromReference(t, peer, reference, configs[s.src], args...)
					})
					// two clients which fail alike would otherwise pass for agreement
					if wantCode != 23 || !slices.ContainsFunc(wantTree, func(line string) bool { return strings.HasPrefix(line, `"other" `) }) {
						t.Fatalf("the real daemon gave exit %d and a tree of %q, expected 23 and the file which does not depend on the one which failed:\n%s", wantCode, wantTree, wantOut)
					}
					gotCode, gotTree, gotOut := run(func(args ...string) (string, error) {
						return pullFromServer(t, peer, s.src, testAuth{}, args...)
					})
					if gotCode != wantCode || !slices.Equal(gotTree, wantTree) {
						t.Errorf("exit %d, tree:\n\t%s\nwant exit %d, tree:\n\t%s\nour output:\n%s\nreference output:\n%s", gotCode, strings.Join(gotTree, "\n\t"), wantCode, strings.Join(wantTree, "\n\t"), gotOut, wantOut)
					}
					// the status of the client is the failure of the open, which would hide a server which then gave up on the connection
					if strings.Contains(gotOut, serveErrorPrefix) {
						t.Errorf("the server failed after the open did:\n%s", gotOut)
					}
				})
			}
		})
	}
}

// openErrorFS is a module of which one file is listed and cannot be opened, as a file of mode 000 is to a user who cannot read it.
type openErrorFS struct {
	fstest.MapFS
	denied string
}

func (f openErrorFS) Open(name string) (fs.File, error) {
	if name == f.denied {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return f.MapFS.Open(name)
}

func TestUpstream_HardLinksOpenErrorNoSend(t *testing.T) {
	for _, version := range []int{26, 29, 30, 31} {
		t.Run(fmt.Sprintf("protocol %d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := startSeededPull(t, version, openErrorFS{fstest.MapFS{"c1": {Data: []byte(openErrorSource)}, "other": {Data: []byte(openErrorOther)}}, "c1"})

				// the list is ".", "c1", and "other"; a generator does not wait for the answer to one request before it makes the next
				for _, ndx := range []int32{1, 2} {
					if err := protocol.WriteSelector(p.sess.out, p.sess.ndx, version, &protocol.Selector{Ndx: ndx, Iflags: protocol.ItemTransfer}); err != nil {
						t.Fatalf("write selector %d: %v", ndx, err)
					}
					if err := protocol.WriteSumHead(p.sess.out, protocol.SumHead{}, version); err != nil {
						t.Fatalf("write sum head: %v", err)
					}
				}

				if version >= 30 {
					_, err := protocol.ReadSelector(p.in, p.sess.recvNdx, version)
					var msg *mux.UnexpectedMsgError
					if !errors.As(err, &msg) || msg.Code != mux.MsgNoSend || len(msg.Payload) != 4 || binary.LittleEndian.Uint32(msg.Payload) != 1 {
						t.Fatalf("answer to the request for the file which cannot be opened = %v, want a MSG_NO_SEND naming it (1)", err)
					}
				}
				sel, err := protocol.ReadSelector(p.in, p.sess.recvNdx, version)
				if err != nil || sel.Ndx != 2 {
					t.Fatalf("next answer = %+v, %v, want the one for the file after it (2)", sel, err)
				}
				if _, err := protocol.ReadSumHead(p.in, version); err != nil {
					t.Fatalf("read sum head: %v", err)
				}
				var got []byte
				delta := protocol.NewDeltaReader(p.in)
				for {
					data, _, isEnd, err := delta.ReadToken()
					if err != nil {
						t.Fatalf("read delta: %v", err)
					}
					if isEnd {
						break
					}
					got = append(got, data...)
				}
				if string(got) != openErrorOther {
					t.Errorf("file after the one which cannot be opened = %q, want %q", got, openErrorOther)
				}
				if _, err := io.ReadFull(p.in, make([]byte, 16)); err != nil {
					t.Fatalf("read file sum: %v", err)
				}

				if err := p.sess.finish(); err != nil {
					t.Fatalf("finish: %v", err)
				}
				p.sess.close() // sends the last goodbye
				if err := serverResult(t, p.done); err != nil {
					t.Errorf("server: %v", err)
				}
			})
		})
	}
}
