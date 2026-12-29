package rsyncfs

// Port of the upstream testsuite test daemon/daemon-list-status.py (upstream rsync @ d22a46ce, "Release 3.5.3").
// https://github.com/RsyncProject/rsync/pull/1213
// https://github.com/RsyncProject/rsync/pull/639
//
// What the upstream test catches: the daemon's answer to a request for its list of modules, which is a "#list" or an empty line where a module name would be, in two respects.  Its status: a list which was asked for and sent is a success, and not the failure which it once ended with, since a listing is how the health of an endpoint is commonly checked, and a failure there made false reports (and failed service instances, for a daemon which a socket starts).  Its layout: the names are in a column which is 15 wide, as it has always been, and from protocol 30 as wide as the longest of the names which are listed (a module with "list = no" is not), unless a long comment would then make the row too long for the buffer of the peer which reads it, in which case the column is no wider than 5117 less the length of the comment (the tab, the newline, and the NUL are the other three of the 5120 bytes which a reader has room for), and it is 15 where the comment is 5102 bytes or more; a peer below protocol 30 is always given 15, since it may read rows into smaller buffers.  The test starts a daemon with a module of an ordinary name and comment, one named with 160 bytes, one with a comment of 5000 bytes, and one with a name of 207 bytes which is not listed, reads the list for both forms of the request at protocol 31, and at protocol 27 for the old width, and then asks for a module which is not there, which has to be refused as an unknown one.
//
// Our implementation: protocol.WriteModuleList writes the same column (counted in bytes, as C's printf counts it, with the same bounds), and Server.doHandshake answers both forms of the request with it, ends the list with "@RSYNCD: EXIT", and returns nil, which is how a Server says that a connection ended in success.  A module which is not to be listed is a module which the caller leaves out of a Server (the library has no "list = no", since which modules a peer may use is what the caller decides for each connection), so the hidden module has no counterpart.
//
// Oracle: a Server of the three modules, asked over a pipe by a raw client which says it speaks protocol 31 and then protocol 27, gives for each form of the request exactly the bytes which the upstream test expects, with the names in columns of 160 (or 15), the row of the long comment in a column of 117 (or 15), and the closing "@RSYNCD: EXIT", and ends without an error; a module which is not there is refused with an "@ERROR: Unknown module 'name'" line, and the Server's own result is an error which says so.  The real daemon of the pinned build, given the configuration of the upstream test (with its hidden module) and the same conversations, gives those same bytes, and exits with success after a listing and with failure after the refusal, and the Server's bytes are identical to the daemon's, also for modules whose comments are 5100, 5101, and 5102 bytes long, where the column falls from 17 to 16 and to 15.  The refusal is only compared as far as "Unknown module", since the daemon goes on to name the module which it was asked for and the Server does not.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
)

// listStatusModule is one module of this port: what a listing says of it, and whether a daemon lists it at all.
type listStatusModule struct {
	name, comment string
	hidden        bool
}

var (
	listStatusLongName    = "long-" + strings.Repeat("n", 155)
	listStatusLongComment = strings.Repeat("c", 5000)
)

// listStatusUpstreamModules are the modules of the upstream test.
func listStatusUpstreamModules() []listStatusModule {
	return []listStatusModule{
		{name: "module", comment: "normal row"},
		{name: listStatusLongName},
		{name: "comment", comment: listStatusLongComment},
		{name: "hidden-" + strings.Repeat("h", 200), hidden: true},
	}
}

// listStatusEdgeModules are modules with comments just either side of where the column narrows, behind a name which makes it wide enough for that to show.
func listStatusEdgeModules() []listStatusModule {
	return []listStatusModule{
		{name: listStatusLongName},
		{name: "edge-5100", comment: strings.Repeat("c", 5100)},
		{name: "edge-5101", comment: strings.Repeat("c", 5101)},
		{name: "edge-5102", comment: strings.Repeat("c", 5102)},
	}
}

// listStatusColumn is name padded with spaces to width, or not at all if it is that long already.
func listStatusColumn(name string, width int) string {
	return name + strings.Repeat(" ", max(0, width-len(name)))
}

// listStatusUpstreamWant is what the upstream test expects of the listing of [listStatusUpstreamModules] for a peer of the protocol version, to the byte, and with the widths written down where they come from.
func listStatusUpstreamWant(version int) string {
	// 160 is the length of the long name, and 117 is the 5117 which a row has room for less its comment of 5000
	normal, narrowed := 15, 15
	if version >= 30 {
		normal, narrowed = 160, 117
	}
	return listStatusColumn("module", normal) + "\tnormal row\n" +
		listStatusLongName + "\t\n" +
		listStatusColumn("comment", narrowed) + "\t" + listStatusLongComment + "\n" +
		"@RSYNCD: EXIT\n"
}

// listStatusEdgeWant is the listing of [listStatusEdgeModules]: the room which a row has less its comment of 5100, 5101, and 5102 is 17, 16, and 15 (the least).
func listStatusEdgeWant(version int) string {
	widths := [3]int{15, 15, 15}
	if version >= 30 {
		widths = [3]int{17, 16, 15}
	}
	return listStatusLongName + "\t\n" +
		listStatusColumn("edge-5100", widths[0]) + "\t" + strings.Repeat("c", 5100) + "\n" +
		listStatusColumn("edge-5101", widths[1]) + "\t" + strings.Repeat("c", 5101) + "\n" +
		listStatusColumn("edge-5102", widths[2]) + "\t" + strings.Repeat("c", 5102) + "\n" +
		"@RSYNCD: EXIT\n"
}

// listStatusServer is a Server of the modules which a daemon would list.
func listStatusServer(t *testing.T, modules []listStatusModule) *Server {
	t.Helper()
	var served []*ServerModule
	for _, m := range modules {
		if !m.hidden {
			served = append(served, &ServerModule{Name: m.name, Comment: m.comment, FS: fstest.MapFS{}})
		}
	}
	s, err := NewServer(served...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// listStatusAsk is the raw client of the upstream test: it reads the greeting of the daemon on conn, says that it speaks the protocol version, makes the request, and reads what follows until the daemon hangs up.
func listStatusAsk(conn io.ReadWriter, version int, request string) (greeting, reply string, err error) {
	if greeting, err = readLine(conn); err != nil {
		return greeting, "", err
	}
	if _, err = fmt.Fprintf(conn, "@RSYNCD: %d.0\n%s\n", version, request); err != nil {
		return greeting, "", err
	}
	var buf bytes.Buffer
	_, err = io.Copy(&buf, conn)
	return greeting, buf.String(), err
}

// listStatusDiff says where two listings first differ, in words short enough to read.
func listStatusDiff(got, want string) string {
	describe := func(row string) string {
		name, comment, _ := strings.Cut(row, "\t")
		return fmt.Sprintf("%.30q (name column of %d bytes, comment of %d)", row, len(name), len(comment))
	}
	gotRows, wantRows := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(gotRows), len(wantRows)) {
		if gotRows[i] != wantRows[i] {
			return fmt.Sprintf("row %d is %s, want %s", i, describe(gotRows[i]), describe(wantRows[i]))
		}
	}
	return fmt.Sprintf("%d rows, want %d", len(gotRows), len(wantRows))
}

func TestUpstream_DaemonListStatus(t *testing.T) {
	for _, version := range []int{31, 27} {
		// "#list" is the request of a client, and the empty line is that of one which names no module
		for _, request := range []string{"#list", ""} {
			t.Run(fmt.Sprintf("protocol %d, request %q", version, request), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := listStatusServer(t, listStatusUpstreamModules())
					serverConn, clientConn := net.Pipe()
					done := serve(t, s, serverConn, clientConn)

					greeting, reply, err := listStatusAsk(clientConn, version, request)
					if err != nil || !strings.HasPrefix(greeting, "@RSYNCD: ") {
						t.Fatalf("greeting %q, then %v", greeting, err)
					}
					if want := listStatusUpstreamWant(version); reply != want {
						t.Errorf("the listing differs: %s", listStatusDiff(reply, want))
					}
					if err := serverResult(t, done); err != nil {
						t.Errorf("the listing ended in %v, want success", err)
					}
				})
			})
		}
	}

	t.Run("a module which is not there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := listStatusServer(t, listStatusUpstreamModules())
			serverConn, clientConn := net.Pipe()
			done := serve(t, s, serverConn, clientConn)

			if _, reply, err := listStatusAsk(clientConn, 31, "missing-module"); err != nil || !strings.HasPrefix(reply, "@ERROR: Unknown module") || strings.Contains(reply, "@RSYNCD: EXIT") {
				t.Errorf("the answer to a module which is not there is %q, %v; want an error of an unknown module", reply, err)
			}
			if err := serverResult(t, done); err == nil || !strings.Contains(err.Error(), "unknown module") {
				t.Errorf("the refusal ended in %v, want it to say that the module is unknown", err)
			}
		})
	})
}

// listStatusConfig writes the configuration of a daemon with the modules, each a directory of nothing, and returns its path.
func listStatusConfig(t *testing.T, modules []listStatusModule) string {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	fmt.Fprintf(&b, "use chroot = no\nlog file = %s\n", filepath.Join(dir, "daemon.log"))
	for _, m := range modules {
		fmt.Fprintf(&b, "[%s]\npath = %s\n", m.name, dir)
		if m.comment != "" {
			fmt.Fprintf(&b, "comment = %s\n", m.comment)
		}
		if m.hidden {
			b.WriteString("list = no\n")
		}
	}
	cfg := filepath.Join(dir, "rsyncd.conf")
	if err := os.WriteFile(cfg, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("write daemon config: %v", err)
	}
	return cfg
}

// listStatusReleaseHasPadding reports whether the rsync at bin is of a release which pads a module list to its longest name, which 3.5.3 was the first to do.
func listStatusReleaseHasPadding(bin string) bool {
	out, _ := exec.Command(bin, "--version").Output()
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(first) // "rsync  version 3.5.3-gd22a46ce  protocol version 33"
	if len(fields) < 3 {
		return false
	}
	var major, minor, patch int
	if n, _ := fmt.Sscanf(fields[2], "%d.%d.%d", &major, &minor, &patch); n < 3 {
		return false
	}
	return slices.Compare([]int{major, minor, patch}, []int{3, 5, 3}) >= 0
}

func TestUpstream_DaemonListStatus_Reference(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in -short mode")
	}
	reference := rsyncBinPaths(t)[0]
	if !listStatusReleaseHasPadding(reference) {
		t.Skipf("%s is of a release which does not pad a module list", reference)
	}

	for _, set := range []struct {
		name    string
		modules []listStatusModule
		want    func(version int) string
	}{
		{"the modules of the upstream test", listStatusUpstreamModules(), listStatusUpstreamWant},
		{"comments either side of the bound", listStatusEdgeModules(), listStatusEdgeWant},
	} {
		t.Run(set.name, func(t *testing.T) {
			config := listStatusConfig(t, set.modules)
			s := listStatusServer(t, set.modules)

			for _, version := range []int{31, 27} {
				for _, request := range []string{"#list", "", "missing-module"} {
					t.Run(fmt.Sprintf("protocol %d, request %q", version, request), func(t *testing.T) {
						dial, daemons := socketDaemonConns(t, reference, config)
						conn, err := dial("")
						if err != nil {
							t.Fatal(err)
						}
						_, want, err := listStatusAsk(conn, version, request)
						_ = conn.Close() // reaps the daemon, which has hung up
						if err != nil {
							t.Fatalf("the real daemon: %v", err)
						}
						status := daemons()[0].exit

						serverConn, clientConn := BufPipe()
						done := serve(t, s, serverConn, clientConn)
						_, got, err := listStatusAsk(clientConn, version, request)
						if err != nil {
							t.Fatalf("the Server: %v", err)
						}
						result := <-done

						if request == "missing-module" {
							// both name the module which they do not know
							if !strings.HasPrefix(want, "@ERROR: Unknown module") || status == nil {
								t.Fatalf("the real daemon answered %q and ended in %v, expected it to refuse with an error", want, status)
							}
							if got != want || result == nil {
								t.Errorf("the Server answered %q and ended in %v, want the daemon's %q and an error", got, result, want)
							}
							return
						}
						if status != nil {
							t.Fatalf("the real daemon ended a listing in %v", status)
						}
						// two identical failures would otherwise pass for agreement
						if expected := set.want(version); want != expected {
							t.Fatalf("the real daemon's listing is not the one expected: %s", listStatusDiff(want, expected))
						}
						if got != want {
							t.Errorf("the Server's listing differs from the real daemon's: %s", listStatusDiff(got, want))
						}
						if result != nil {
							t.Errorf("the Server ended a listing in %v, want success", result)
						}
					})
				}
			}
		})
	}
}
