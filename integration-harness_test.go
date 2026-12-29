package rsyncfs

// Shared plumbing for integration tests which use real rsync binaries with no network at all:
//
//   - real daemons are handed an accepted socket, the way inetd runs them (see startDaemon)
//   - real clients reach real daemons through "RSYNC_CONNECT_PROG" too, with this test binary bridging between them
//   - real clients reach our Server through "RSYNC_CONNECT_PROG", which re-executes this test binary as a one-connection daemon on the socket it is given
//
// Every process is bound to a deadline, so a protocol desync fails the test rather than hanging it or leaving orphans behind.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// serveDirEnv switches the test binary into one-connection daemon mode, serving the named directory
	serveDirEnv      = "RSYNCFS_TEST_SERVE_DIR"
	servePasswordEnv = "RSYNCFS_TEST_SERVE_PASSWORD"
	serveFailEnv     = "RSYNCFS_TEST_SERVE_FAIL"     // a file which the server fails to read to the end
	serveDigestEnv   = "RSYNCFS_TEST_SERVE_DIGEST"   // the auth digest the server insists on
	serveVanishEnv   = "RSYNCFS_TEST_SERVE_VANISH"   // a file which is listed but gone by the time it is opened
	serveGoneEnv     = "RSYNCFS_TEST_SERVE_GONE"     // a file or directory which is listed but gone once the first file is opened
	serveOpenEnv     = "RSYNCFS_TEST_SERVE_OPEN"     // a file which is listed but opens as something else (see unopenableFromSpec)
	serveBlockEnv    = "RSYNCFS_TEST_SERVE_MAXBLOCK" // the longest block length the server takes
	serveOfferEnv    = "RSYNCFS_TEST_SERVE_OFFER"    // the one auth digest the server offers
	// bridgeDaemonEnv and bridgeConfigEnv switch the test binary into a bridge to a real daemon
	bridgeDaemonEnv = "RSYNCFS_TEST_BRIDGE_DAEMON"
	bridgeConfigEnv = "RSYNCFS_TEST_BRIDGE_CONFIG"

	// serveErrorPrefix marks a server-side failure in the combined output of the real client
	serveErrorPrefix = "go-rsyncfs server error: "

	testModule = "m"
	testUser   = "alice"

	// processTimeout is how long a real client may take, scaled the way the other wall clock deadlines are (see race-on_test.go): a transfer of more than 2 GiB is the one which does not fit in it on a runner with a few cores
	processTimeout = 30 * time.Second * raceSlowdown
)

func TestMain(m *testing.M) {
	if bin := os.Getenv(bridgeDaemonEnv); bin != "" {
		standIn("bridge: ", func(conn io.ReadWriter) error { return bridgeDaemon(conn, bin, os.Getenv(bridgeConfigEnv)) })
	}
	if dir := os.Getenv(serveDirEnv); dir != "" {
		standIn(serveErrorPrefix, func(conn io.ReadWriter) error { return serveOne(conn, dir, os.Getenv(servePasswordEnv)) })
	}
	os.Exit(m.Run())
}

// standIn runs the far end of the connection which a real client opened through "RSYNC_CONNECT_PROG", reports a failure behind errorPrefix, and exits.  That far end is the client's child, and rsync 3.0 and 3.1 can crash when it exits while they are printing that the connection closed: their SIGCHLD handler changes errno beneath the conversion loop in rwrite, which then runs off the end of the message (the loop is guarded from 3.2.0, for upstream bug 11338).  So only our sending side is closed at first, and the exit waits for the client to hang up.
func standIn(errorPrefix string, run func(io.ReadWriter) error) {
	// the real client does not necessarily wait for us, so never outlive the test that started it
	time.AfterFunc(processTimeout, func() { os.Exit(3) })
	fail := func(err error) { fmt.Fprintln(os.Stderr, errorPrefix+err.Error()) }
	// standard input and output are the same socket
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		fail(err)
		os.Exit(1)
	}
	status := 0
	if err := run(conn); err != nil {
		fail(err)
		status = 1
	}
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite() // the client may be gone already
		_, _ = io.Copy(io.Discard, conn)
	}
	os.Exit(status)
}

// serveOne serves dir as [testModule] for the single connection conn, requiring password authentication when password is non-empty.
func serveOne(conn io.ReadWriter, dir, password string) error {
	mod := &ServerModule{Name: testModule, FS: os.DirFS(dir)}
	if name := os.Getenv(serveFailEnv); name != "" {
		mod.FS = failingFS{FS: mod.FS, name: name}
	}
	if name := os.Getenv(serveVanishEnv); name != "" {
		mod.FS = vanishingFS{FS: mod.FS, name: name}
	}
	if name := os.Getenv(serveGoneEnv); name != "" {
		mod.FS = newDepartingFS(mod.FS, name)
	}
	if spec := os.Getenv(serveOpenEnv); spec != "" {
		var err error
		if mod.FS, err = unopenableFromSpec(mod.FS, spec); err != nil {
			return err
		}
	}
	if password != "" {
		mod.AuthCallback = testAuthCallback(password)
		if want := os.Getenv(serveDigestEnv); want != "" {
			mod.AuthCallback = func(user, digest, challenge string) ([]byte, error) {
				if digest != want {
					return nil, fmt.Errorf("authenticating with %q, not %q", digest, want)
				}
				return testAuthCallback(password)(user, digest, challenge)
			}
		}
	}
	s, err := NewServer(mod)
	if err != nil {
		return err
	}
	if offer := os.Getenv(serveOfferEnv); offer != "" {
		s.Greeting.Digests = []string{offer}
	}
	if limit := os.Getenv(serveBlockEnv); limit != "" {
		if s.MaxBlockLength, err = strconv.Atoi(limit); err != nil {
			return err
		}
	}
	return s.HandleConnection(conn)
}

// askChecksums rewrites the arguments a [Client] sends so that the daemon is also asked for -c, which the Client itself has no use for.
type askChecksums struct{ io.ReadWriteCloser }

func (c askChecksums) Write(p []byte) (int, error) {
	if _, err := c.ReadWriteCloser.Write(bytes.Replace(p, []byte("-logDtpH"), []byte("-clogDtpH"), 1)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// rsyncPeer is one real rsync implementation (a binary, optionally pinned to an older protocol) to test against.
type rsyncPeer struct {
	name     string
	bin      string
	protocol int // 0 means the binary's own default
}

// rsyncPeers returns every available binary at its default protocol, plus the current build pinned to each older protocol version.
func rsyncPeers(t *testing.T) []rsyncPeer {
	t.Helper()
	var peers []rsyncPeer
	for _, bin := range rsyncBinPaths(t) {
		base := filepath.Base(bin)
		peers = append(peers, rsyncPeer{name: base, bin: bin})
		if base != "rsync" {
			continue
		}
		current, ok := daemonProtoVersionFor(t, bin)
		if !ok {
			continue
		}
		for v := 20; v < current; v++ {
			peers = append(peers, rsyncPeer{name: base + "-protocol-" + strconv.Itoa(v), bin: bin, protocol: v})
		}
	}
	return peers
}

// testAuth is the password each end of [pullFromServer] holds; an empty server password means no authentication.
type testAuth struct{ server, client string }

// pullFromServer runs the real client peer against our Server serving srcDir, returning the client's combined output.  A server-side error counts as a failure even when the client is satisfied.
func pullFromServer(t *testing.T, peer rsyncPeer, srcDir string, auth testAuth, args ...string) (string, error) {
	t.Helper()
	out, err := runClient(t, peer, args, "RSYNC_PASSWORD="+auth.client, serveDirEnv+"="+srcDir, servePasswordEnv+"="+auth.server)
	if err == nil && strings.Contains(out, serveErrorPrefix) {
		err = fmt.Errorf("client succeeded but the server failed")
	}
	return out, err
}

// runClient runs the real client peer with this test binary as its "RSYNC_CONNECT_PROG", in whichever role env selects.
func runClient(t *testing.T, peer rsyncPeer, args []string, env ...string) (string, error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), processTimeout)
	defer cancel()
	if peer.protocol != 0 {
		args = append([]string{"--protocol=" + strconv.Itoa(peer.protocol)}, args...)
	}
	cmd := exec.CommandContext(ctx, peer.bin, args...)
	// the race detector sleeps for a second before a process exits (its atexit_sleep_ms), and each connection starts a copy of this binary, which is where most of the time of a test goes when it is built with -race: the copies have nothing left to report at their exit
	race := strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0")
	cmd.Env = append(append(os.Environ(), "RSYNC_CONNECT_PROG='"+self+"'", "GORACE="+race), env...)
	cmd.Dir = t.TempDir() // a client which crashes leaves its core here rather than in the source tree
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// moduleURL is the source argument a real client uses to reach our Server through [pullFromServer].
func moduleURL(path string) string {
	return "rsync://" + testUser + "@localhost/" + testModule + "/" + path
}

// writeDaemonConfig writes a daemon config serving srcDir as [testModule], with any extra module lines appended, and returns its path.
func writeDaemonConfig(t *testing.T, srcDir string, extra ...string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "rsyncd.conf")
	body := fmt.Sprintf("use chroot = no\nlog file = %s\n[%s]\npath = %s\n%s\n", filepath.Join(dir, "daemon.log"), testModule, srcDir, strings.Join(extra, "\n"))
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatalf("write daemon config: %v", err)
	}
	return cfg
}

// boundaryFiles is deterministic binary content with sizes chosen around the places where checksum code goes wrong: high bytes (the rolling sum is signed), and lengths where data plus the 4-byte seed lands on a 64-byte MD4 block boundary.
func boundaryFiles() map[string][]byte {
	rng := rand.New(rand.NewSource(0x5167))
	files := make(map[string][]byte)
	for _, size := range []int{0, 1, 59, 60, 63, 64, 124, 700, 7000, 262144} {
		data := make([]byte, size)
		rng.Read(data)
		files["f"+strconv.Itoa(size)] = data
	}
	return files
}

// writeFiles materializes files under dir with a fixed, old modification time.
func writeFiles(t *testing.T, dir string, files map[string][]byte, mtime time.Time) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
}

var rsyncStat = regexp.MustCompile(`(?m)^(Literal data|Matched data): ([0-9,]+)`)

// transferStats extracts the literal and matched byte counts from "rsync --stats" output.
func transferStats(t *testing.T, out string) (literal, matched int64) {
	t.Helper()
	seen := 0
	for _, m := range rsyncStat.FindAllStringSubmatch(out, -1) {
		n, err := strconv.ParseInt(strings.ReplaceAll(m[2], ",", ""), 10, 64)
		if err != nil {
			t.Fatalf("parse %q: %v", m[0], err)
		}
		seen++
		if m[1] == "Literal data" {
			literal = n
		} else {
			matched = n
		}
	}
	if seen != 2 {
		t.Fatalf("no transfer statistics in rsync output:\n%s", out)
	}
	return literal, matched
}

// testAuthCallback accepts any user with the given password.
func testAuthCallback(password string) func(string, string, string) ([]byte, error) {
	return func(_, digest, challenge string) ([]byte, error) {
		return PasswordAuth(password)(digest, challenge)
	}
}

var rsyncReceived = regexp.MustCompile(`(?m)^Total bytes (?:received|read): ([0-9,]+)`)

// bytesReceived extracts the client's count of bytes it received from "rsync --stats" output, which a client pulling from a daemon takes from the statistics the daemon sends.
func bytesReceived(t *testing.T, out string) int64 {
	t.Helper()
	m := rsyncReceived.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no received byte count in rsync output:\n%s", out)
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(m[1], ",", ""), 10, 64)
	if err != nil {
		t.Fatalf("parse %q: %v", m[0], err)
	}
	return n
}

// rsyncBinPaths returns every rsync binary available for testing: the built .upstream/rsync (when present) followed by the pinned static builds in .upstream/old_versions/, oldest protocol first.  The test skips when none are found.
func rsyncBinPaths(t *testing.T) []string {
	t.Helper()
	repoRoot := repoRootDir(t)
	var bins []string
	// the bare "rsync" is the .upstream build when it exists; otherwise fall back to an rsync on PATH (the submodule may be uncloned or the build may be absent); either way its advertised protocol is not documented, so it is keyed as the sentinel "rsync" in daemonProtoVersion
	build := filepath.Join(repoRoot, ".upstream", "rsync")
	if info, err := os.Stat(build); err == nil && !info.IsDir() {
		bins = append(bins, build)
	} else if pathRsync, err := exec.LookPath("rsync"); err == nil {
		bins = append(bins, pathRsync)
	}
	oldVersions := filepath.Join(repoRoot, ".upstream", "old_versions")
	if dirs, err := os.ReadDir(oldVersions); err == nil {
		for _, d := range dirs {
			if !d.IsDir() && strings.HasPrefix(d.Name(), "rsync_") {
				bins = append(bins, filepath.Join(oldVersions, d.Name()))
			}
		}
	}
	if len(bins) == 0 {
		t.Skip("no rsync binary found in .upstream/, .upstream/old_versions/, or on PATH")
	}
	return bins
}

// repoRootDir finds the repository root.  It prefers a directory that holds the .upstream submodule, but the tests run from the package directory (the repo root) regardless, so when the submodule is not cloned it falls back to the working directory rather than failing -- the PATH lookup in rsyncBinPaths still works without it.
func repoRootDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal("getwd: ", err)
	}
	root := dir
	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, ".upstream")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return root
}

// sha is a short fingerprint of file content for tree comparisons.
func sha(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:8]
}

// daemonProtoVersion is the protocol version each pinned old_versions binary advertises, from .upstream/old_versions/binaries.json.  The key is the binary's base name.  The pinned builds have a fixed, documented protocol; the bare "rsync" (the .upstream build or an rsync found on PATH) is not pinned, so its advertised protocol is read from its own `--version` output (see daemonProtoVersionFor) instead of being listed here.
var daemonProtoVersion = map[string]int{
	"rsync_2.6.0": 27,
	"rsync_3.0.0": 30,
	"rsync_3.1.0": 31,
	"rsync_3.1.3": 31,
	"rsync_3.2.0": 31,
	"rsync_3.2.7": 31,
	"rsync_3.3.0": 31,
	"rsync_3.4.0": 32,
	"rsync_3.4.1": 32,
	"rsync_3.4.2": 32,
	"rsync_3.4.3": 32,
	"rsync_3.4.4": 32,
	"rsync_3.5.0": 32,
	"rsync_3.5.1": 33,
	"rsync_3.5.2": 33,
}

// daemonProtoVersionFor returns the protocol version the daemon at binPath advertises in its greeting -- the value the client negotiates down to when its own maximum is higher.  Pinned old_versions builds carry a documented protocol; any other binary (the bare "rsync") reports its own via `rsync --version`, whose first line reads "... protocol version N".  The second return value is false when the version cannot be determined.
func daemonProtoVersionFor(t *testing.T, binPath string) (int, bool) {
	t.Helper()
	base := filepath.Base(binPath)
	if v, known := daemonProtoVersion[base]; known {
		return v, true
	}
	out, err := exec.Command(binPath, "--version").Output()
	if err != nil {
		return 0, false
	}
	line := strings.SplitN(string(out), "\n", 2)[0]
	const marker = "protocol version "
	i := strings.Index(line, marker)
	if i < 0 {
		return 0, false
	}
	rest := line[i+len(marker):]
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == 0 {
		return 0, false
	}
	v, err := strconv.Atoi(rest[:j])
	if err != nil {
		return 0, false
	}
	return v, true
}
