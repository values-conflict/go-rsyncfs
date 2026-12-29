package rsyncfs

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// stream is our end of the socket a daemon is given: a Unix one, or a TCP one for the release which will not take a Unix one (see [inetdSockets]).
type stream interface {
	net.Conn
	CloseWrite() error
}

// daemonConn is a connection to a real rsync daemon process.
type daemonConn struct {
	stream
	cmd    *exec.Cmd
	cancel context.CancelFunc
	once   sync.Once
	exit   error // how the process ended, once it has been closed
}

// Close hangs up on the daemon and reaps it.
func (c *daemonConn) Close() error {
	c.once.Do(func() {
		_ = c.stream.Close()  // the daemon may already be gone
		c.exit = c.cmd.Wait() // most tests leave the status alone, since failures show up as protocol errors
		c.cancel()
	})
	return nil
}

// socketDaemon returns a ConnectFunc which starts a fresh daemon process for every connection.
func socketDaemon(t *testing.T, rsyncBin, config string) func(string) (io.ReadWriteCloser, error) {
	t.Helper()
	dial, _ := socketDaemonConns(t, rsyncBin, config)
	return dial
}

// socketDaemonConns is [socketDaemon] which also returns the daemons it has started, for how they ended (see [daemonConn.exit]).
func socketDaemonConns(t *testing.T, rsyncBin, config string) (func(string) (io.ReadWriteCloser, error), func() []*daemonConn) {
	t.Helper()
	var (
		mu    sync.Mutex
		conns []*daemonConn
	)
	dial := func(string) (io.ReadWriteCloser, error) {
		ctx, cancel := context.WithTimeout(t.Context(), processTimeout)
		c, err := startDaemon(ctx, rsyncBin, config)
		if err != nil {
			cancel()
			return nil, err
		}
		c.cancel = cancel
		t.Cleanup(func() { _ = c.Close() })
		mu.Lock()
		defer mu.Unlock()
		conns = append(conns, c)
		return c, nil
	}
	return dial, func() []*daemonConn {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(conns)
	}
}

// startDaemon starts a daemon process serving one connection, handing it an accepted socket as its standard input.  rsync recognizes that as being run by inetd, so it behaves exactly like a listening daemon, with no ports involved.  Two lookalikes are *not* equivalent: "rsync --server --daemon" over pipes is the remote shell flavor, which sends its error messages to stderr instead of to the client, and current rsync does not accept an unnamed socket pair as an inetd socket.
func startDaemon(ctx context.Context, rsyncBin, config string) (*daemonConn, error) {
	ours, theirs, err := inetdSockets(rsyncBin)
	if err != nil {
		return nil, err
	}
	defer theirs.Close()

	// should rsync ever fail to recognize the socket, these keep it from detaching into a daemon which outlives the test or listens beyond loopback
	cmd := exec.CommandContext(ctx, rsyncBin, "--daemon", "--no-detach", "--address=127.0.0.1", "--config="+config)
	cmd.Stdin = theirs
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		_ = ours.Close()
		return nil, err
	}
	c := &daemonConn{stream: ours, cmd: cmd, cancel: func() {}}
	if err := ours.SetDeadline(time.Now().Add(processTimeout)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// unixInetd caches [takesUnixInetd] by binary.
var unixInetd sync.Map

// takesUnixInetd reports whether a daemon takes a Unix socket as the inetd socket it is started on.  Every release does but 3.5.1, whose check wants an IP peer (`is_inetd_socket()` in clientserver.c), which 3.5.2 widened to a Unix socket with a name.  A daemon which does not take it is no inetd daemon but a listening one, and so never answers.
func takesUnixInetd(rsyncBin string) bool {
	if v, ok := unixInetd.Load(rsyncBin); ok {
		return v.(bool)
	}
	out, _ := exec.Command(rsyncBin, "--version").Output()
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(first) // "rsync  version 3.5.1  protocol version 33"
	takes := len(fields) < 3 || (fields[2] != "3.5.1" && !strings.HasPrefix(fields[2], "3.5.1-"))
	unixInetd.Store(rsyncBin, takes)
	return takes
}

// inetdSockets returns a connected pair of stream sockets: ours, and theirs, the file which becomes the daemon's standard input.  They are a Unix pair wherever the daemon takes one, so that no port is bound, and otherwise a loopback TCP pair, on a port which only lives until it has accepted the one connection.
func inetdSockets(rsyncBin string) (ours stream, theirs *os.File, err error) {
	if !takesUnixInetd(rsyncBin) {
		l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, nil, err
		}
		defer l.Close()
		c, err := net.DialTCP("tcp", nil, l.Addr().(*net.TCPAddr))
		if err != nil {
			return nil, nil, err
		}
		accepted, err := l.AcceptTCP()
		if err != nil {
			_ = c.Close()
			return nil, nil, err
		}
		defer accepted.Close()
		f, err := accepted.File()
		if err != nil {
			_ = c.Close()
			return nil, nil, err
		}
		return c, f, nil
	}

	// not t.TempDir, whose long paths overflow the socket address
	dir, err := os.MkdirTemp("", "rsyncfs")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	addr := &net.UnixAddr{Name: filepath.Join(dir, "daemon"), Net: "unix"}
	l, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	c, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return nil, nil, err
	}
	accepted, err := l.AcceptUnix()
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	defer accepted.Close()
	f, err := accepted.File()
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	return c, f, nil
}

// bridgeDaemon connects client to a fresh daemon until the daemon hangs up, so that a real client can reach it through "RSYNC_CONNECT_PROG".
func bridgeDaemon(client io.ReadWriter, rsyncBin, config string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processTimeout)
	defer cancel()
	c, err := startDaemon(ctx, rsyncBin, config)
	if err != nil {
		return err
	}
	defer c.Close()
	go func() {
		_, _ = io.Copy(c, client) // ends when the client hangs up
		_ = c.CloseWrite()
	}()
	_, err = io.Copy(client, c)
	return err
}
