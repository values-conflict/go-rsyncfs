package rsyncfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// transferState carries the per-connection state of the post-handshake transfer phase.  It is the Go equivalent of the daemon-side globals the upstream sender code keeps in options: the client's request, the negotiated algorithms, the I/O mode split, and the file list.
type transferState struct {
	// traffic is the transport, counting the bytes from the start of the connection
	traffic *countingConn
	in      io.Reader // selector/sums channel: mux reader for proto >= 30, raw before
	out     io.Writer // flist/data channel: the mux writer
	mw      *mux.Writer
	ver     int
	seed    int32
	// maxBlock is the longest block length which the client may ask for (Server.MaxBlockLength)
	maxBlock int32

	// seedFix mirrors upstream proper_seed_order (CF_CHKSUM_SEED_FIX).
	seedFix bool
	// checksum is the negotiated strong-hash name ("md5" or "md4").
	checksum string
	// varint is upstream xfer_flags_as_varint (CF_VARINT_FLIST_FLAGS).
	varint bool
	// safeFlist is upstream use_safe_inc_flist (CF_SAFE_FLIST, or proto >= 31).
	safeFlist bool
	// id0Names is upstream xmit_id0_names (CF_ID0_NAMES).
	id0Names bool

	mod *ServerModule
	req *request
	// shallow limits the list to the first level (see shallowRule)
	shallow bool

	// entries is the file list in upstream flist sort order (flist_sort_and_clean / f_name_cmp).  Index i is the NDX of entries[i] on the wire.
	entries []fileEntry

	// ioError is the union of the IOERR bits for trouble met so far
	ioError int

	// sent records which file list indexes have already been served on this connection (upstream FLAG_FILE_SENT)
	sent map[int32]bool

	// the compressed NDX delta states span the whole connection (upstream keeps them in static variables)
	inNdx, outNdx *protocol.NdxState

	// shuttingDown is upstream shutting_down: the conversation is in its final goodbye
	shuttingDown bool
}

// The exit statuses which a client is told when a connection fails (upstream RERR_PROTOCOL and RERR_UNSUPPORTED).
const (
	exitProtocol    = 2
	exitUnsupported = 4
)

// maxDrainBytes is how much a client may go on sending to a connection which has failed before the [Server] stops reading it.  What a client which is about to stop can have in flight is what the socket buffers of both ends hold, and this is well beyond that, while a client which never stops is not followed for long.
const maxDrainBytes = 16 << 20

// exitDelay is how long a conversation which failed waits before its connection is closed, when it has no wait of its own to give the peer its time (upstream msleep(100) in _exit_cleanup, for a server which exits with a status).
const exitDelay = 100 * time.Millisecond

// exitStatus is an error which has a status of its own to end the connection with, where any other is a failure of the protocol.
type exitStatus struct {
	code uint32
	err  error
}

func (e *exitStatus) Error() string { return e.err.Error() }
func (e *exitStatus) Unwrap() error { return e.err }

// doServerSender runs the daemon-side transfer phase after the handshake:
// filter list, file list, selector loop with data transfer, stats, and the final goodbye.  It is fully sequential -- the client's generator and the daemon exchange messages in a fixed order, so no concurrent read/write is needed (upstream do_server_sender in main.c).
func (s *Server) doServerSender(conn *countingConn, h *handshakeResult) error {
	st := &transferState{
		traffic:   conn,
		in:        conn,
		ver:       h.ver,
		seed:      h.seed,
		maxBlock:  s.maxBlockLength(),
		seedFix:   h.seedFix,
		checksum:  h.checksum,
		varint:    h.varint,
		safeFlist: h.safeFlist,
		id0Names:  h.id0Names,
		mod:       h.module,
		req:       h.req,
		sent:      make(map[int32]bool),
		inNdx:     &protocol.NdxState{},
		outNdx:    &protocol.NdxState{},
	}
	// the daemon's output is multiplexed on every supported protocol version (upstream io_start_multiplex_out in rsync_module for proto < 23 and in start_server for proto >= 23); for proto < 23 the mux was already started in doHandshake before the seed, so reuse its writer; otherwise the mux starts here; the client's output only becomes framed from proto 30 on (upstream io_start_multiplex_out in client_run), so below that the input stays a plain byte stream
	if h.outMw != nil {
		st.mw = h.outMw
	} else {
		st.mw = mux.NewWriter(conn)
	}
	st.out = st.mw
	if h.ver >= 30 {
		in := mux.NewReader(conn)
		in.LogSink = s.LogSink
		st.in = in
	}
	// push pending mux output to the wire before each read; upstream's iobuf does the same inside perform_io: whenever it blocks waiting for input it first writes the pending output, so an echo (an NDX_DONE reply, say) can never sit in the send buffer while the daemon blocks on the very read that the client is waiting on that echo to unblock
	st.in = &flushBeforeRead{inner: st.in, flush: st.flush}

	if err := st.serve(); err != nil {
		return st.abort(err)
	}
	return nil
}

// serve is the conversation of the transfer phase, from the client's filter list to its last goodbye.
func (st *transferState) serve() error {
	// a client pushing to us sends no filter list unless it wants deletions, so refuse it before reading anything
	if !st.req.sender {
		reason := "pushing to this server is not supported"
		if st.mod.ReadOnly {
			reason = "module is read only"
		}
		return st.refuse(reason)
	}
	filtered, err := st.recvFilterList()
	if err != nil {
		return err
	}
	if len(st.req.unsupported) > 0 {
		return st.refuse("unsupported option: " + strings.Join(st.req.unsupported, ", "))
	}
	if filtered {
		return st.refuse("filter rules (--exclude, --include, --filter, etc) are not supported")
	}

	if err := st.buildFileList(); err != nil {
		return err
	}
	if err := st.sendFileList(); err != nil {
		return err
	}
	// an empty file list ends the connection immediately (upstream do_server_sender exits when flist->used == 0)
	if len(st.entries) == 0 {
		return nil
	}
	if err := st.sendFiles(); err != nil {
		return err
	}
	if err := st.flush(); err != nil {
		return err
	}
	if err := st.sendStats(); err != nil {
		return err
	}
	if err := st.readFinalGoodbye(); err != nil {
		return err
	}
	return st.flush()
}

// refuse tells the client why its request cannot be served and returns that as an error, which [transferState.abort] ends the connection with.
func (st *transferState) refuse(reason string) error {
	if err := st.mw.SendMsg(mux.MsgErrorXfer, logLine("ERROR: "+reason)); err != nil {
		return fmt.Errorf("refusing request (%s): %w", reason, err)
	}
	return &exitStatus{exitUnsupported, fmt.Errorf("refused request: %s", reason)}
}

// abort ends a connection which failed with err, as upstream's exit_cleanup does while its peer is still there, and returns err.  From protocol 31 the client is told the status in MSG_ERROR_EXIT (a failure of the protocol, unless err has a status of its own), and is then read until it answers in kind or hangs up (upstream noop_io_until_death, cleanup.c:262-276).  The wait is what keeps the close from resetting a connection with requests of the client's still unread, which can take the status from the client before it has read it.  Where a client neither answers nor hangs up, the wait ends with the deadline which the caller has set on the transport.
//
// Nothing is sent, and nothing waited for, when the transport has failed (upstream leaves out RERR_SOCKETIO and RERR_STREAMIO), or when the client has said that it is leaving (upstream answers that itself, and the client is waiting for the close).  Below protocol 31, and in the final goodbye (upstream shutting_down, where the client is waiting for the close and has its own status by then), a daemon sender just exits, after the delay which it takes upstream to do so (exitDelay): a close at once resets the connection under a client which has not yet finished with it, and gives it a stream error in place of its own status.
func (st *transferState) abort(err error) error {
	if st.traffic.failed != nil || errors.Is(err, mux.ErrPeerExit) {
		return err
	}
	if st.ver < 31 || st.shuttingDown {
		time.Sleep(exitDelay)
		return err
	}
	code := uint32(exitProtocol)
	var status *exitStatus
	if errors.As(err, &status) {
		code = status.code
	}
	if st.mw.SendMsg(mux.MsgErrorExit, binary.LittleEndian.AppendUint32(nil, code)) != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(st.in, maxDrainBytes)) // ends at the client's answer or hangup, or at the first failure of the stream
	return err
}

// flushBeforeRead wraps a reader and pushes pending mux output to the wire before each read that would otherwise block on the transport.
// It mirrors the upstream iobuf behavior of draining the output buffer while waiting for input (perform_io), which keeps the daemon and the client's generator from deadlocking on an unflushed echo.
type flushBeforeRead struct {
	inner io.Reader
	flush func() error
}

func (f *flushBeforeRead) Read(p []byte) (int, error) {
	if err := f.flush(); err != nil {
		return 0, err
	}
	return f.inner.Read(p)
}

// maxFilterRuleLength bounds one peer-supplied filter rule (upstream BIGPATHBUFLEN).
const maxFilterRuleLength = 4096 + 1024

// recvFilterList consumes the pattern list the generator sends before the file list: the legacy exclude list below proto 29 (upstream recv_exclude_list) or the full filter list from proto 29 on (upstream recv_filter_list).  Both are a run of int32-length-prefixed strings terminated by a zero length.  Filtering is not implemented beyond the one rule old clients use to list a single level (see shallowRule), so filtered reports whether there was anything else.
func (st *transferState) recvFilterList() (filtered bool, err error) {
	for {
		length, err := protocol.ReadInt32(st.in)
		if err != nil {
			return false, fmt.Errorf("read filter list length: %w", err)
		}
		if length == 0 {
			return filtered, nil
		}
		if length < 0 || length >= maxFilterRuleLength {
			return false, fmt.Errorf("invalid filter rule length %d", length)
		}
		rule := make([]byte, length)
		if _, err := io.ReadFull(st.in, rule); err != nil {
			return false, fmt.Errorf("read filter rule: %w", err)
		}
		if strings.TrimPrefix(string(rule), "- ") == shallowRule {
			st.shallow = true
		} else {
			filtered = true
		}
	}
}

// shallowRule excludes everything below the first level.  Old clients list a directory without recursion by asking for recursion together with this rule.
const shallowRule = "/*/*"

// sendFiles runs the selector loop until the generator is finished (upstream send_files): echo each selector, serve the sum-struct-driven delta transfer for ITEM_TRANSFER selectors, and echo NDX_DONE between phases.
func (st *transferState) sendFiles() error {
	phase := 0
	maxPhase := 1
	if st.ver >= 29 {
		maxPhase = 2
	}
	ioErrorBefore := st.ioError

	for {
		sel, err := protocol.ReadSelector(st.in, st.inNdx, st.ver)
		if err != nil {
			return fmt.Errorf("read selector: %w", err)
		}

		if sel.Ndx == protocol.NdxDone {
			phase++
			if phase > maxPhase {
				break
			}
			if err := st.echoNdx(sel.Ndx); err != nil {
				return err
			}
			continue
		}
		if sel.Ndx == protocol.NdxFlistEOF {
			// incremental-recursive sub-lists are not supported; the client only uses them when it negotiated CF_INC_RECURSE, which this server never advertises
			return fmt.Errorf("unexpected NDX_FLIST_EOF (unsupported inc-recursive mode)")
		}
		if sel.Ndx == ndxDelStats {
			if err := st.echoDelStats(); err != nil {
				return err
			}
			continue
		}
		if sel.Ndx < 0 {
			return fmt.Errorf("invalid file index %d", sel.Ndx)
		}
		// proto-29 keep-alive: a selector with ndx == len(flist) and iflags == ITEM_IS_NEW is discarded without an echo (upstream read_ndx_and_attrs read_loop)
		if st.ver < 30 && sel.Ndx == int32(len(st.entries)) && sel.Iflags == protocol.ItemIsNew {
			continue
		}
		if int(sel.Ndx) >= len(st.entries) {
			return fmt.Errorf("file-list index %d out of range (0 - %d)", sel.Ndx, len(st.entries)-1)
		}

		// non-transfer selectors (metadata-only, like ITEM_IS_NEW without ITEM_TRANSFER) are echoed and dropped, as is every selector of a dry run, which carries no sum struct
		if sel.Iflags&protocol.ItemTransfer == 0 || st.req.dryRun {
			if err := st.echoSelector(sel); err != nil {
				return err
			}
			continue
		}
		if phase == 2 {
			return fmt.Errorf("got transfer request in phase 2")
		}

		if err := st.sendFile(st.entries[sel.Ndx], sel); err != nil {
			return err
		}
	}

	if st.ioError != ioErrorBefore && st.ver >= 30 {
		if err := st.sendIOError(st.ioError); err != nil {
			return err
		}
	}
	// upstream send_files ends by writing one more NDX_DONE after the loop (it arrives as the receiver's phase-3 marker)
	return st.echoNdx(protocol.NdxDone)
}

// ndxDelStats is the special NDX value for delete statistics (proto 31+ delete passes).
const ndxDelStats int32 = -3

// echoDelStats reads the generator's delete statistics and sends them back, matching read_ndx_and_attrs' NDX_DEL_STATS handling in a daemon sender.
func (st *transferState) echoDelStats() error {
	var stats [5]int32
	for i := range stats {
		var err error
		if stats[i], err = protocol.ReadVarint(st.in); err != nil {
			return fmt.Errorf("read del_stats varint %d: %w", i, err)
		}
	}
	if err := st.echoNdx(ndxDelStats); err != nil {
		return err
	}
	for i, v := range stats {
		if err := protocol.WriteVarint(st.out, v); err != nil {
			return fmt.Errorf("write del_stats varint %d: %w", i, err)
		}
	}
	return nil
}

// echoNdx writes a bare NDX value (NDX_DONE echoes, NDX_DEL_STATS).
func (st *transferState) echoNdx(ndx int32) error {
	if st.ver >= 30 {
		return st.outNdx.WriteNdx(st.out, ndx)
	}
	return protocol.WriteInt32(st.out, ndx)
}

// echoSelector re-encodes a selector to the client (upstream write_ndx_and_attrs, minus the xattr request which this server never sends).
func (st *transferState) echoSelector(sel *protocol.Selector) error {
	return protocol.WriteSelector(st.out, st.outNdx, st.ver, sel)
}

// sendFile serves one file transfer (upstream send_files' transfer branch + receive_sums + match_sums).  The wire order matches upstream:
// read the generator's sum struct first, then echo the selector and the sum head back, and finally stream the delta (match tokens or literal data) and the whole-file checksum.  The delta direction is daemon-to-client: the generator's block checksums describe the client's local file, and the daemon streams either match tokens (reuse a local block) or literal data.
func (st *transferState) sendFile(entry fileEntry, sel *protocol.Selector) error {
	// read the generator's sum struct (upstream receive_sums)
	sh, sums, err := st.receiveSums(st.sent[sel.Ndx])
	if err != nil {
		return err
	}

	// below proto 29 the generator sends a (null) sum struct for every item, directories included; there is no data to transfer for a non-regular entry, so serve an empty body; from proto 30 on a transfer request for a non-regular file is a protocol error (upstream send_files)
	var (
		content io.Reader
		size    int64
	)
	if entry.mode.IsRegular() {
		f, info, err := openRegular(st.mod.FS, entry.source)
		if err != nil {
			return st.notSent(sel.Ndx, entry, err)
		}
		defer f.Close() // only ever read, so there is nothing to lose
		content, size = f, info.Size()
	} else if st.ver >= 30 {
		return fmt.Errorf("transfer request for non-regular file %q", entry.name)
	}
	sum, err := protocol.NewFileHash(st.checksum, st.ver, st.seed)
	if err != nil {
		return err
	}
	src := newFileWindow(content, size, sh.BLength, sum)

	// echo the selector (upstream write_ndx_and_attrs), then the sum head back to the receiver (upstream write_sum_head)
	if err := st.echoSelector(sel); err != nil {
		return err
	}
	if err := protocol.WriteSumHead(st.out, sh, st.ver); err != nil {
		return fmt.Errorf("write sum head: %w", err)
	}

	if err := st.matchSums(src, sh, sums); err != nil {
		return err
	}
	st.sent[sel.Ndx] = true
	// it is too late to take the file back, so the checksum already sent cannot match, and this says why (upstream send_files)
	if src.err != nil {
		st.ioError |= protocol.IOERRGeneral
		var pathErr *fs.PathError
		cause := src.err
		if errors.As(cause, &pathErr) {
			cause = pathErr.Err
		}
		if err := st.complain("read errors mapping %q (in %s): %v", entry.source, st.mod.Name, cause); err != nil {
			return err
		}
	}
	return st.flush()
}

// openRegular opens a file to be sent, which must still be a regular file.
func openRegular(fsys fs.FS, name string) (fs.File, fs.FileInfo, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("no longer a regular file")
	}
	if err != nil {
		_ = f.Close() // the earlier failure is the one worth reporting
		return nil, nil, err
	}
	return f, info, nil
}

// notSent tells the client that a file it asked for cannot be sent, and carries on (upstream send_files).
func (st *transferState) notSent(ndx int32, entry fileEntry, cause error) error {
	// a file which is not there has vanished, which is a warning, unless the directory it was listed under is gone too, which is the error of failing to go into that directory; failing to open it for any other reason is an error
	if errors.Is(cause, fs.ErrNotExist) {
		if dir, err := st.sourceDirError(entry); err != nil {
			st.ioError |= protocol.IOERRGeneral
			if err := st.fail("change_dir", dir, err); err != nil {
				return err
			}
		} else if err := st.vanished(entry.source); err != nil {
			return err
		}
	} else if err := st.fail("send_files failed to open", entry.source, cause); err != nil {
		return err
	}
	if st.ver < 30 {
		return nil
	}
	return st.mw.SendMsg(mux.MsgNoSend, binary.LittleEndian.AppendUint32(nil, uint32(ndx)))
}

// sourceDirError reports why the directory which an entry was listed under can no longer be entered, or nil when it can.  That directory is the one a sender goes into before it opens a name there (the directory part of the argument which brought the entry in, upstream change_pathname), and the module's root for an argument with none.  It is only known for an entry whose path ends in its listed name, which is not so of one reached through a link, and that one is not checked.
func (st *transferState) sourceDirError(entry fileEntry) (string, error) {
	var dir string
	switch {
	case entry.source == entry.name:
		dir = "."
	case strings.HasSuffix(entry.source, "/"+entry.name):
		dir = strings.TrimSuffix(entry.source, "/"+entry.name)
	default:
		return "", nil
	}
	info, err := fs.Stat(st.mod.FS, dir)
	if err == nil && !info.IsDir() {
		err = errors.New("not a directory")
	}
	return dir, err
}

// readFinalGoodbye consumes the generator's final NDX_DONE exchange (upstream read_final_goodbye): a plain int for proto < 29, a compressed NDX for proto 29+, and a double NDX_DONE with an echo for proto 31+.
func (st *transferState) readFinalGoodbye() error {
	// the final goodbye arrived with protocol 24
	if st.ver < 24 {
		return nil
	}
	st.shuttingDown = true
	first, err := st.readGoodbyeNdx()
	if err != nil {
		return fmt.Errorf("read final goodbye: %w", err)
	}
	if first != protocol.NdxDone {
		return fmt.Errorf("invalid packet at end of run (%d)", first)
	}
	if st.ver < 31 {
		return nil
	}
	if err := st.echoNdx(protocol.NdxDone); err != nil {
		return err
	}
	second, err := st.readGoodbyeNdx()
	if err != nil {
		// the generator's final NDX_DONE arrives as an EOF on some connection teardown paths; upstream's kluge_around_eof tolerates it, so treat a clean EOF as the second goodbye
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("read final goodbye (second): %w", err)
	}
	if second != protocol.NdxDone {
		return fmt.Errorf("invalid packet at end of run (%d)", second)
	}
	return nil
}

// readGoodbyeNdx reads the next NDX of the goodbye, answering any delete statistics which precede it.
func (st *transferState) readGoodbyeNdx() (int32, error) {
	for {
		if st.ver < 29 {
			return protocol.ReadInt32(st.in)
		}
		sel, err := protocol.ReadSelector(st.in, st.inNdx, st.ver)
		if err != nil {
			return 0, err
		}
		if sel.Ndx != ndxDelStats {
			return sel.Ndx, nil
		}
		if err := st.echoDelStats(); err != nil {
			return 0, err
		}
	}
}

// flush pushes pending mux output to the wire.
func (st *transferState) flush() error {
	return st.mw.Flush()
}
