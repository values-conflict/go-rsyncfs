package rsyncfs

// Port of the upstream testsuite test daemon/daemon-early-exec.py (upstream rsync @ d22a46ce, "Release 3.5.3").
//
// What the upstream test catches: a client run with --early-input=FILE sends the bytes of the file to the daemon ahead of the module name, as a line "#early_input=<length>" and then that many raw bytes, so that a daemon whose module has an "early exec" command (which runs before the module's own checks, with the name of the module in its environment) can give them to it on its standard input.  The test starts a daemon whose command writes down the module name and what it read, runs a client with --early-input of a file which holds "EARLY-PAYLOAD", and asks that the transfer succeeds and the command was given "early|EARLY-PAYLOAD".
//
// The hook half of the test has no counterpart here: that is a daemon as a process, which runs a command of its configuration with the module's name in its environment, and a Server has no "early exec" (the library runs no commands, since what happens around a connection is the caller's to arrange).  This port covers the protocol half, which is what a Server has to do for the same client to get as far as a hook would be run.
//
// Our implementation: Server.doHandshake reads the line ahead of the module name as start_daemon_session does, with a length of 1 to 5120 (BIGPATHBUFLEN) which strtol reads as it reads any number, so that a sign, white space before the digits, and anything after them are not errors, and takes that many bytes off the connection without looking at them, as a daemon with no "early exec" does, and goes on to the module line.  Any other length is refused with "@ERROR: invalid early_input length", and any other line which starts with a "#" and is not "#list" with "@ERROR: Unknown command" and the line.
//
// Oracle: a raw protocol 31 client over a pipe makes each of those conversations with a Server, and the first line of the answer is the one which the upstream daemon gives.  It is "@RSYNCD: OK" for a payload of any length from 1 to 5120 bytes and of any content, also bytes which look like requests and a line end, which are not read as lines; the refusal for a length of 0, -1, 5121, a number too large for any integer, no number at all, and "abc"; the unknown command for "#frob" with and without early input, and for a second early_input line; and a payload which is cut short by the client hanging up ends the connection in an error naming the early input, and not in a wait.  The real daemon of the pinned build gives the same answers, which keeps the list of them honest.  A real client of every release which has the option (3.2.0 and those before it have not), run with --early-input to pull from a Server, ends with the exit status and the tree which it has when it pulls from the real daemon, for a file of 13 bytes, a file of lines, one of the most which a client sends (5120 bytes), and an empty file, of which it sends nothing.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

// earlyCase is one conversation of this port: what a client writes after its greeting, and what a daemon is to make of it.
type earlyCase struct {
	name    string
	request []byte // everything which the client writes after the greeting
	hangUp  bool   // the client hangs up once it has written it, without waiting for an answer
	reply   string // the first line of the answer, which is empty where the daemon says nothing
	err     string // a word of the error which the Server ends in, where it ends in one which is not the client hanging up
}

// earlyInput is the line which says that length bytes of early input follow, and then those of payload, which a client has no business sending fewer or more of than the length says.
func earlyInput(length string, payload []byte) []byte {
	return append([]byte("#early_input="+length+"\n"), payload...)
}

// earlyFile is the early input of a client whose file is payload, with the length which is true of it.
func earlyFile(payload []byte) []byte { return earlyInput(strconv.Itoa(len(payload)), payload) }

// earlyCases are the conversations of this port, whose module is [testModule].
func earlyCases() []earlyCase {
	const (
		ok      = "@RSYNCD: OK"
		invalid = "@ERROR: invalid early_input length"
	)
	payload := []byte("EARLY-PAYLOAD")
	module := []byte(testModule + "\n")
	refused := func(length string) earlyCase {
		return earlyCase{name: "the length " + length, request: earlyInput(length, nil), reply: invalid, err: "invalid early_input length"}
	}

	return []earlyCase{
		{name: "the payload of the upstream test", request: slices.Concat(earlyFile(payload), module), reply: ok},
		// 13 bytes which a daemon that read them as lines would answer in some other way
		{name: "a payload which looks like requests", request: slices.Concat(earlyFile([]byte("#list\n"+testModule+"\n\n\n\n\n")), module), reply: ok},
		{name: "a payload which is a line end", request: slices.Concat(earlyFile([]byte("\n")), module), reply: ok},
		{name: "the most", request: slices.Concat(earlyFile(bytes.Repeat([]byte("0123456789abcdef"), 320)), module), reply: ok},
		// a length is read as C's strtol reads one
		{name: "a length with a sign", request: slices.Concat(earlyInput("+13", payload), module), reply: ok},
		{name: "a length with a space before it", request: slices.Concat(earlyInput(" 13", payload), module), reply: ok},
		{name: "a length with words after it", request: slices.Concat(earlyInput("13 bytes", payload), module), reply: ok},
		{name: "early input before a list", request: slices.Concat(earlyFile(payload), []byte("#list\n")), reply: fmt.Sprintf("%-15s\tnormal row", testModule)},
		refused("0"),
		refused("-1"),
		refused("5121"),
		refused("99999999999999999999"),
		refused("abc"),
		refused(""),
		{name: "an unknown command", request: []byte("#frob\n"), reply: "@ERROR: Unknown command '#frob'", err: "unknown command"},
		{name: "a lone hash", request: []byte("#\n"), reply: "@ERROR: Unknown command '#'", err: "unknown command"},
		{name: "an unknown command after early input", request: slices.Concat(earlyFile(payload), []byte("#frob\n")), reply: "@ERROR: Unknown command '#frob'", err: "unknown command"},
		{name: "a second early_input line", request: slices.Concat(earlyFile([]byte("abc")), []byte("#early_input=3\n")), reply: "@ERROR: Unknown command '#early_input=3'", err: "unknown command"},
		{name: "a payload which is cut short", request: earlyInput("100", []byte("0123456789")), hangUp: true, err: "early input"},
	}
}

// earlyConverse is the raw client of this port over conn, which it closes: it reads the greeting of the daemon, says that it speaks protocol 31, writes the request of the case, and returns the first line which the daemon answers it with, unless the case has the client hang up first.  The request is written while the answer is read, so that a daemon which answers before it has read all of it (the wrong answer, to a request which is not understood) is a mismatch and not a conversation in which both ends wait.
func earlyConverse(conn io.ReadWriteCloser, tc earlyCase) (reply string, err error) {
	defer conn.Close()
	if greeting, err := readLine(conn); err != nil || !strings.HasPrefix(greeting, "@RSYNCD: ") {
		return "", fmt.Errorf("greeting %q: %v", greeting, err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write(slices.Concat([]byte("@RSYNCD: 31.0\n"), tc.request))
		written <- err
	}()
	if tc.hangUp {
		// whatever the daemon says before it sees the hangup, which is nothing if it is waiting for the rest
		go func() { _, _ = io.Copy(io.Discard, conn) }()
		if err := <-written; err != nil {
			return "", fmt.Errorf("write the request: %w", err)
		}
		return "", nil
	}
	reply, _ = readLine(conn) // empty where the daemon has hung up
	// the writing has ended, or ends with the hangup
	_ = conn.Close()
	<-written
	return reply, nil
}

func TestUpstream_DaemonEarlyExec(t *testing.T) {
	for _, tc := range earlyCases() {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := NewServer(&ServerModule{Name: testModule, Comment: "normal row", FS: fstest.MapFS{}})
				if err != nil {
					t.Fatal(err)
				}
				serverConn, clientConn := net.Pipe()
				done := serve(t, s, serverConn, clientConn)

				reply, err := earlyConverse(clientConn, tc)
				if err != nil {
					t.Fatal(err)
				}
				if reply != tc.reply {
					t.Errorf("the answer is %.80q, want %q", reply, tc.reply)
				}
				// a connection which went on is hung up on by the client, and one which did not has ended by now
				result := serverResult(t, done)
				switch {
				case tc.err != "":
					if result == nil || !strings.Contains(result.Error(), tc.err) {
						t.Errorf("the Server ended in %v, want an error with %q in it", result, tc.err)
					}
				case result != nil && !hungUp(result):
					t.Errorf("the Server ended in %v, want success or a client which hung up", result)
				}
			})
		})
	}
}

func TestUpstream_DaemonEarlyExec_Reference(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	reference := rsyncBinPaths(t)[0]
	config := writeDaemonConfig(t, t.TempDir(), "comment = normal row")

	for _, tc := range earlyCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dial, daemons := socketDaemonConns(t, reference, config)
			conn, err := dial("")
			if err != nil {
				t.Fatal(err)
			}
			reply, err := earlyConverse(conn, tc) // which reaps the daemon, as it closes the connection
			if err != nil {
				t.Fatal(err)
			}
			if reply != tc.reply {
				t.Errorf("the real daemon's answer is %.80q, want %q", reply, tc.reply)
			}
			if status := daemons()[0].exit; tc.err != "" && status == nil {
				t.Errorf("the real daemon ended in success, want it to end in an error")
			}
		})
	}
}

// earlyInputKnown reports whether the rsync at bin takes --early-input, which releases from 3.2.7 do and 3.2.0 does not: it is a usage error where the option is not known.
func earlyInputKnown(bin string) bool {
	return exec.Command(bin, "--early-input="+os.DevNull, "--version").Run() == nil
}

// TestUpstream_DaemonEarlyExec_RealClient has every real client which sends early input pull from a Server and from the real daemon, each with a file of early input, and compares what it ends with.
func TestUpstream_DaemonEarlyExec_RealClient(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	reference := rsyncBinPaths(t)[0]
	src := t.TempDir()
	writeFiles(t, src, map[string][]byte{
		"hello.txt":     []byte("hello\n"),
		"sub/inner.txt": []byte("inner\n"),
		"big":           boundaryFiles()["f7000"],
	}, time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC))
	config := writeDaemonConfig(t, src)

	inputs := []struct {
		name string
		data []byte
	}{
		{"13 bytes", []byte("EARLY-PAYLOAD")},
		{"lines which look like requests", []byte("#list\n@RSYNCD: OK\nm\n\x00\xff\n")},
		{"the most", bytes.Repeat([]byte("0123456789abcdef"), 320)},
		{"an empty file", nil},
	}

	for _, peer := range rsyncPeers(t) {
		t.Run(peer.name, func(t *testing.T) {
			t.Parallel()
			if !earlyInputKnown(peer.bin) {
				t.Skipf("%s has no --early-input", peer.name)
			}
			for _, input := range inputs {
				t.Run(input.name, func(t *testing.T) {
					file := filepath.Join(t.TempDir(), "early-input")
					if err := os.WriteFile(file, input.data, 0o600); err != nil {
						t.Fatal(err)
					}
					pull := func(run func(args ...string) (string, error)) (int, []string, string) {
						dest := t.TempDir()
						out, err := run("-a", "--early-input="+file, moduleURL(""), dest+"/")
						return exitCode(err), snapshot(t, dest), out
					}
					wantCode, wantTree, wantOut := pull(func(args ...string) (string, error) {
						return pullFromReference(t, peer, reference, config, args...)
					})
					// two identical failures would otherwise pass for agreement
					if wantCode != 0 || len(wantTree) == 0 {
						t.Fatalf("the real daemon gave exit %d and %d entries:\n%s", wantCode, len(wantTree), wantOut)
					}
					gotCode, gotTree, gotOut := pull(func(args ...string) (string, error) {
						return pullFromServer(t, peer, src, testAuth{}, args...)
					})
					if gotCode != wantCode || !slices.Equal(gotTree, wantTree) {
						t.Errorf("exit %d, tree:\n\t%s\nwant exit %d, tree:\n\t%s\nour output:\n%s\nreference output:\n%s", gotCode, strings.Join(gotTree, "\n\t"), wantCode, strings.Join(wantTree, "\n\t"), gotOut, wantOut)
					}
				})
			}
		})
	}
}
