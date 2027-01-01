package rsyncfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// exitPayload is the payload of a MSG_ERROR_EXIT with the given status.
func exitPayload(status uint32) []byte { return binary.LittleEndian.AppendUint32(nil, status) }

// askForMissingIndex has the client ask for a file which the list does not have, which a server can only end the conversation over.
func (p *legacyPull) askForMissingIndex(t *testing.T) {
	t.Helper()
	if err := protocol.WriteSelector(p.sess.out, p.sess.ndx, p.version, &protocol.Selector{Ndx: 99, Iflags: protocol.ItemTransfer}); err != nil {
		t.Fatalf("write selector: %v", err)
	}
	if p.sess.mw != nil {
		if err := p.sess.mw.Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
	}
}

// TestServerWaitsForTheClientAfterAFailure pins how a [Server] ends a conversation which failed, at each protocol version.  From protocol 31 the client is told the status in MSG_ERROR_EXIT and the server then reads on, taking what the client still sends, until the client answers in kind or hangs up (upstream noop_io_until_death), since closing the connection under a client with requests in flight resets it, and a reset can take the status from the client before it has read it.  Below 31 a daemon sender just exits.
func TestServerWaitsForTheClientAfterAFailure(t *testing.T) {
	for version := protocol.MinProtocolVersion; version <= protocol.CurrentProtocolVersion; version++ {
		for _, ending := range []string{"hangs up", "answers"} {
			t.Run(fmt.Sprintf("proto=%d/%s", version, ending), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					p := startLegacyPull(t, version, fstest.MapFS{"a": {Data: []byte("hello")}})
					p.askForMissingIndex(t)
					code, payload, err := p.sess.mr.RecvMsg()

					if version < 31 {
						if err == nil {
							t.Fatalf("a message of code %d (%x) came before the hangup, want none", code, payload)
						}
						if err := serverResult(t, p.done); err == nil || !strings.Contains(err.Error(), "out of range") {
							t.Errorf("server: %v, want the index which is out of range", err)
						}
						return
					}

					if err != nil || code != mux.MsgErrorExit || !bytes.Equal(payload, exitPayload(exitProtocol)) {
						t.Fatalf("first message = code %d, %x, %v, want MSG_ERROR_EXIT with status %d", code, payload, err, exitProtocol)
					}
					// the client had more requests on their way
					p.askForMissingIndex(t)
					synctest.Wait()
					select {
					case err := <-p.done:
						t.Fatalf("the server ended the connection, with %v, before the client answered or hung up", err)
					default:
					}

					switch ending {
					case "hangs up":
						_ = p.conn.Close()
					case "answers":
						if err := p.sess.mw.SendMsg(mux.MsgErrorExit, exitPayload(exitProtocol)); err != nil {
							t.Fatalf("answer: %v", err)
						}
					}
					if err := serverResult(t, p.done); err == nil || !strings.Contains(err.Error(), "out of range") {
						t.Errorf("server: %v, want the index which is out of range", err)
					}
				})
			})
		}
	}
}

// TestServerDoesNotWaitForAClientWhichIsLeaving pins that a client which has said it is leaving is not answered and not waited for: it is waiting for the close.
func TestServerDoesNotWaitForAClientWhichIsLeaving(t *testing.T) {
	for version := 31; version <= protocol.CurrentProtocolVersion; version++ {
		t.Run(fmt.Sprintf("proto=%d", version), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p := startLegacyPull(t, version, fstest.MapFS{"a": {Data: []byte("hello")}})
				if err := p.sess.mw.SendMsg(mux.MsgErrorExit, exitPayload(1)); err != nil {
					t.Fatalf("send: %v", err)
				}
				if err := serverResult(t, p.done); !errors.Is(err, mux.ErrPeerExit) {
					t.Errorf("server: %v, want the client's exit", err)
				}
				if code, payload, err := p.sess.mr.RecvMsg(); err == nil {
					t.Errorf("the client was sent a message of code %d (%x), want none", code, payload)
				}
			})
		})
	}
}

// TestReadFinalGoodbyeIsShuttingDown pins that a failure in the final goodbye is one of a conversation which is shutting down, which upstream ends with no MSG_ERROR_EXIT and no wait for the client (shutting_down), since the client is waiting for the close and has its own status by then.  A conversation which has no final goodbye (before protocol 24) never is.
func TestReadFinalGoodbyeIsShuttingDown(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		ver  int
		want bool
	}{
		{23, false},
		{24, true},
		{29, true},
		{31, true},
		{33, true},
	} {
		var wire bytes.Buffer
		if tt.ver >= 24 {
			if err := protocol.WriteSelector(&wire, &protocol.NdxState{}, tt.ver, &protocol.Selector{Ndx: 5, Iflags: protocol.ItemTransfer}); err != nil {
				t.Fatalf("proto %d: write selector: %v", tt.ver, err)
			}
			if tt.ver < 29 {
				wire.Reset()
				_ = protocol.WriteInt32(&wire, 5)
			}
		}
		st := &transferState{ver: tt.ver, in: &wire, inNdx: &protocol.NdxState{}, outNdx: &protocol.NdxState{}, mw: mux.NewWriter(io.Discard)}
		err := st.readFinalGoodbye()
		if tt.want && (err == nil || !strings.Contains(err.Error(), "invalid packet at end of run (5)")) {
			t.Errorf("proto %d: final goodbye of the index 5: %v, want an invalid packet", tt.ver, err)
		}
		if st.shuttingDown != tt.want {
			t.Errorf("proto %d: shuttingDown = %v after the final goodbye, want %v", tt.ver, st.shuttingDown, tt.want)
		}
	}
}

// endless is a peer which never stops sending, and counts what was taken of it.
type endless struct{ taken int }

func (e *endless) Read(p []byte) (int, error) {
	e.taken += len(p)
	return len(p), nil
}

// TestAbort checks what a failed conversation is ended with, at the edges: which statuses, which peers are told, and how far a peer is read.
func TestAbort(t *testing.T) {
	t.Parallel()
	failure := errors.New("invalid file index -5")
	for _, tt := range []struct {
		name     string
		ver      int
		goodbye  bool  // the conversation is in its final goodbye
		failed   error // what the transport failed with, if it did
		err      error
		want     []byte        // the payload of the MSG_ERROR_EXIT which is sent, or nil for none
		waitsFor time.Duration // the delay before the connection may be closed
	}{
		{"a broken protocol", 31, false, nil, failure, exitPayload(exitProtocol), 0},
		{"a refusal", 33, false, nil, &exitStatus{exitUnsupported, failure}, exitPayload(exitUnsupported), 0},
		{"a refusal, wrapped", 31, false, nil, fmt.Errorf("serve: %w", &exitStatus{exitUnsupported, failure}), exitPayload(exitUnsupported), 0},
		{"below protocol 31", 30, false, nil, failure, nil, exitDelay},
		{"in the final goodbye", 33, true, nil, failure, nil, exitDelay},
		{"a transport which has failed", 31, false, io.ErrClosedPipe, failure, nil, 0},
		{"a client which is leaving", 31, false, nil, fmt.Errorf("read selector: %w", mux.ErrPeerExit), nil, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var wire bytes.Buffer
				st := &transferState{ver: tt.ver, shuttingDown: tt.goodbye, traffic: &countingConn{failed: tt.failed}, mw: mux.NewWriter(&wire), in: bytes.NewReader(nil)}
				start := time.Now()
				if got := st.abort(tt.err); got != tt.err {
					t.Errorf("abort returned %v, want %v", got, tt.err)
				}
				if waited := time.Since(start); waited != tt.waitsFor {
					t.Errorf("waited %v before returning, want %v", waited, tt.waitsFor)
				}
				if tt.want == nil {
					if wire.Len() != 0 {
						t.Errorf("sent %x, want nothing", wire.Bytes())
					}
					return
				}
				if code, payload, err := mux.NewReader(&wire).RecvMsg(); err != nil || code != mux.MsgErrorExit || !bytes.Equal(payload, tt.want) {
					t.Errorf("sent code %d, %x, %v, want MSG_ERROR_EXIT with %x", code, payload, err, tt.want)
				}
			})
		})
	}

	t.Run("a client which says all it will", func(t *testing.T) {
		t.Parallel()
		in := bytes.NewReader(make([]byte, 5000))
		st := &transferState{ver: 31, traffic: &countingConn{}, mw: mux.NewWriter(io.Discard), in: in}
		st.abort(failure)
		if in.Len() != 0 {
			t.Errorf("%d bytes of what the client sent were left unread", in.Len())
		}
	})

	t.Run("a client which never stops", func(t *testing.T) {
		t.Parallel()
		in := &endless{}
		st := &transferState{ver: 31, traffic: &countingConn{}, mw: mux.NewWriter(io.Discard), in: in}
		st.abort(failure)
		if in.taken != maxDrainBytes {
			t.Errorf("read %d bytes of a client which never stops, want %d", in.taken, maxDrainBytes)
		}
	})
}
