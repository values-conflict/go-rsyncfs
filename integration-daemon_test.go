package rsyncfs

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// daemonConn is a connection to a real rsync daemon process.
type daemonConn struct {
	*net.UnixConn
	cmd    *exec.Cmd
	cancel context.CancelFunc
	once   sync.Once
	exit   error // how the process ended, once it has been closed
}

// Close hangs up on the daemon and reaps it.
func (c *daemonConn) Close() error {
	c.once.Do(func() {
		_ = c.UnixConn.Close() // the daemon may already be gone
		c.exit = c.cmd.Wait()  // most tests leave the status alone, since failures show up as protocol errors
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
	// not t.TempDir, whose long paths overflow the socket address
	dir, err := os.MkdirTemp("", "rsyncfs")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	addr := &net.UnixAddr{Name: filepath.Join(dir, "daemon"), Net: "unix"}
	l, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, err
	}
	defer l.Close()
	ours, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		return nil, err
	}
	accepted, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	defer accepted.Close()
	theirs, err := accepted.File()
	if err != nil {
		return nil, err
	}
	defer theirs.Close()

	// should rsync ever fail to recognize the socket, these keep it from detaching into a daemon which outlives the test or listens beyond loopback
	cmd := exec.CommandContext(ctx, rsyncBin, "--daemon", "--no-detach", "--address=127.0.0.1", "--config="+config)
	cmd.Stdin = theirs
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &daemonConn{UnixConn: ours, cmd: cmd, cancel: func() {}}
	if err := ours.SetDeadline(time.Now().Add(processTimeout)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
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
