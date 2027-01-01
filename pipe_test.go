package rsyncfs

import (
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Tests which put a [Server] on one end of an in-memory pipe run in a [synctest] bubble, where a conversation which stalls fails at once instead of waiting out the test timeout.  The exceptions are those which watch the clock to catch a slow matcher, since a bubble's clock only moves while everything in it is blocked.

// serve has s handle one end of an in-memory pipe, returning where its result will be reported.  The other end is hung up when the test ends, so that a test which gives up does not leave the server waiting.
func serve(t *testing.T, s *Server, server, client io.ReadWriteCloser) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- s.HandleConnection(server)
	}()
	t.Cleanup(func() { _ = client.Close() })
	return done
}

// serverResult returns what the server made of a connection, which it must be finished with once nothing else can happen, and once the moment which a server gives a failed conversation before it closes (see [exitDelay]) has passed.  It is only for use inside a bubble.
func serverResult(t *testing.T, done <-chan error) error {
	t.Helper()
	time.Sleep(exitDelay)
	synctest.Wait()
	select {
	case err := <-done:
		return err
	default:
		t.Fatal("the server is still waiting on the connection")
		return nil
	}
}

// hungUp reports whether a server's complaint is only that its client went away.
func hungUp(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

// served is the record of the connections made through a [dialServer] dialer.
type served struct {
	mu      sync.Mutex
	dials   int
	pending []servedConn // those whose results have not been taken
}

type servedConn struct {
	client io.Closer
	done   <-chan error
}

// count returns the number of connections made.
func (r *served) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dials
}

// results returns what the server made of each connection since the last call, all of which it must be finished with.  It is only for use inside a bubble.
func (r *served) results(t *testing.T) []error {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for _, c := range r.pending {
		errs = append(errs, serverResult(t, c.done))
	}
	r.pending = nil
	return errs
}

// dialServer returns a Client.Dial which serves every connection from s in memory.  By the end of the test the server must be finished with every connection, and may only have complained that a client hung up, or in words containing one of expected.
func dialServer(t *testing.T, s *Server, expected ...string) (func(string) (io.ReadWriteCloser, error), *served) {
	t.Helper()
	r := &served{}
	t.Cleanup(func() {
		for i, c := range r.pending {
			select {
			case err := <-c.done:
				if err != nil && !hungUp(err) && !slices.ContainsFunc(expected, func(want string) bool { return strings.Contains(err.Error(), want) }) {
					t.Errorf("server, on connection %d of those unclaimed: %v", i+1, err)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("server did not finish with connection %d of those unclaimed", i+1)
				_ = c.client.Close()
				<-c.done
			}
		}
	})
	return func(string) (io.ReadWriteCloser, error) {
		server, client := BufPipe()
		done := make(chan error, 1)
		go func() {
			defer server.Close()
			done <- s.HandleConnection(server)
		}()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.dials++
		r.pending = append(r.pending, servedConn{client, done})
		return client, nil
	}, r
}
