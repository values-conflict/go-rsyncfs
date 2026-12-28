package rsyncfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// ErrIncompleteList reports that the daemon hit I/O errors while building a file list, so entries may be missing from it.  [Client.ReadDir] returns it along with the entries which were listed, and a name which cannot be found carries it in addition to [fs.ErrNotExist].
var ErrIncompleteList = errors.New("incomplete file list: the daemon reported I/O errors")

// DefaultMaxListMemory is the memory which one file list may take unless a [Client]'s MaxListMemory says otherwise: 512MB, which holds over a million entries with names of ordinary length.  Upstream limits no more than each single allocation (--max-alloc, 1GB), so a directory of many millions of names which it lists is one which a Client needs to be given more for.
const DefaultMaxListMemory = 512 << 20

// entryOverhead is what an entry takes besides its name and link target: the [protocol.FlistEntry], and its share of the slices and maps around it.
const entryOverhead = 256

// maxClosingBytes is how much a daemon may say between an empty file list and its hangup before the [Client] stops listening: a few log messages, where a daemon does not choose how much a Client reads.
const maxClosingBytes = 64 << 10

var errListTooLarge = errors.New("the daemon's file list is larger than Client.MaxListMemory allows")

// list asks the daemon for q, in a connection of its own, and returns the entries having checked that they are what was asked for.  incomplete is non-nil when some entries may be missing.
func (c *Client) list(q query) (entries []*protocol.FlistEntry, incomplete, err error) {
	s, entries, incomplete, err := c.ask(q)
	if err != nil {
		return nil, nil, err
	}
	defer s.close()
	// an empty list ends the connection at once
	if s.listed > 0 {
		if err := s.finish(); err != nil {
			return nil, nil, fmt.Errorf("finish session: %w", err)
		}
		// protocol 30 may report the list's I/O errors in a message which trails it
		if incomplete == nil && s.mr.IOError()&protocol.IOERRValidMask != 0 {
			incomplete = s.mr.WithXferDiags(ErrIncompleteList)
		}
	}
	return entries, incomplete, nil
}

// readList reads the file list sent in answer to q, with its id lists and I/O errors, leaving the session at the start of the selector phase.  Entries which were not asked for are a protocol error.
func (s *session) readList(q query) (entries []*protocol.FlistEntry, incomplete, err error) {
	fr := protocol.NewFlistReader(s.in, s.version, s.varintFlist)
	// the options requested uid, gid, devices, links, and hard links
	fr.SetPreserveHardlinks(true)

	var unrepresentable []string
	limit := s.maxList
	if limit <= 0 {
		limit = DefaultMaxListMemory
	}
	budget := limit
	for {
		e, err := fr.ReadEntry()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read file list: %w", s.mr.WithXferDiags(err))
		}
		if budget -= entryOverhead + int64(len(e.Name)+len(e.LinkTarget)); budget < 0 {
			return nil, nil, fmt.Errorf("%w (%d bytes)", errListTooLarge, limit)
		}
		switch {
		case s.byRules:
			if !q.rulesAllow(e.Name) {
				return nil, nil, fmt.Errorf("daemon sent unrequested name %q", e.Name)
			}
			if !utf8.ValidString(e.Name) {
				unrepresentable = append(unrepresentable, e.Name)
				continue
			}
		case !q.contents:
			if e.Name != path.Base(q.path) {
				return nil, nil, fmt.Errorf("daemon sent unrequested name %q", e.Name)
			}
		case e.Name == ".":
		case strings.Contains(e.Name, "/") || e.Name == ".." || e.Name == "":
			return nil, nil, fmt.Errorf("daemon sent unrequested name %q", e.Name)
		case !utf8.ValidString(e.Name):
			// a perfectly good file which io/fs has no way to name
			unrepresentable = append(unrepresentable, e.Name)
			continue
		}
		entries = append(entries, e)
	}
	s.listed = len(entries) + len(unrepresentable)

	users, err := s.readIDList()
	if err != nil {
		return nil, nil, fmt.Errorf("read uid list: %w", err)
	}
	groups, err := s.readIDList()
	if err != nil {
		return nil, nil, fmt.Errorf("read gid list: %w", err)
	}
	for _, e := range entries {
		if e.UserName == "" {
			e.UserName = users[e.UID]
		}
		if e.GroupName == "" {
			e.GroupName = groups[e.GID]
		}
	}

	ioError := fr.IOError()
	if s.version < 30 {
		trailer, err := protocol.ReadInt32(s.in)
		if err != nil {
			return nil, nil, fmt.Errorf("read io_error trailer: %w", err)
		}
		ioError |= int(trailer) & protocol.IOERRValidMask
	}
	// with an empty list nothing else will be asked, and the daemon is on its way out, so wait for it to end rather than hanging up on it
	// - a release as old as 2.6.0 which found I/O errors (a name which does not exist, say) ends by complaining to us, and if we have hung up it cannot, so it ends with RERR_STREAMIO in place of its own status
	// - protocol 30 without a safe file list reports its I/O errors in a message which follows the list
	if s.listed == 0 {
		_, _ = io.Copy(io.Discard, io.LimitReader(s.in, maxClosingBytes)) // ends at the hangup; only the messages on the way are of interest
	}
	ioError |= int(s.mr.IOError()) & protocol.IOERRValidMask
	switch {
	case ioError != 0:
		incomplete = s.mr.WithXferDiags(ErrIncompleteList)
	case len(unrepresentable) > 0:
		incomplete = fmt.Errorf("%w: names which are not valid UTF-8: %q", ErrIncompleteList, unrepresentable)
	}
	if s.byRules {
		if entries, err = s.ruledAnswer(q, entries); err != nil {
			return nil, nil, err
		}
	}
	return entries, incomplete, nil
}

// readIDList reads one uid or gid name list: a run of (id, name) pairs terminated by a zero id, followed by the name for id 0 when CF_ID0_NAMES is negotiated (upstream recv_id_list / recv_user_name).
func (s *session) readIDList() (map[int32]string, error) {
	names := make(map[int32]string)
	for {
		var (
			id  int32
			err error
		)
		if s.version >= 30 {
			id, err = protocol.ReadVarint(s.in)
		} else {
			id, err = protocol.ReadInt32(s.in)
		}
		if err != nil {
			return nil, err
		}
		if id == 0 && !s.id0Names {
			return names, nil
		}
		var length [1]byte
		if _, err := io.ReadFull(s.in, length[:]); err != nil {
			return nil, err
		}
		name := make([]byte, length[0])
		if _, err := io.ReadFull(s.in, name); err != nil {
			return nil, err
		}
		if len(names) < maxIDNames {
			names[id] = string(name)
		}
		if id == 0 {
			return names, nil
		}
	}
}

// maxIDNames bounds how many names from a peer's id list are retained.
const maxIDNames = 64 * 1024

// lstat returns the module's entry for name, without following a final symbolic link.  Errors are [*fs.PathError]s for op.
func (c *Client) lstat(op, name string) (*protocol.FlistEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	// the module root is only listed as part of its contents
	q := query{path: name, contents: name == "."}
	entries, incomplete, err := c.list(q)
	if err != nil {
		return nil, &fs.PathError{Op: op, Path: name, Err: err}
	}
	if e := findEntry(entries, path.Base(name)); e != nil {
		return e, nil
	}
	return nil, &fs.PathError{Op: op, Path: name, Err: errors.Join(fs.ErrNotExist, incomplete)}
}

// findEntry returns the entry called name, or nil.
func findEntry(entries []*protocol.FlistEntry, name string) *protocol.FlistEntry {
	for _, e := range entries {
		if e.Name == name {
			return e
		}
	}
	return nil
}

// linkTarget returns the module path which the symbolic link e, found at name, leads to.  A target which is absolute or climbs out of the module is refused.
func (c *Client) linkTarget(name string, e *protocol.FlistEntry) (string, error) {
	dir := path.Dir(name)
	if dir != "." && containsDotDot(e.LinkTarget) {
		// ".." is relative to where the link really is, which its name does not say if there are links on the way
		physical, _, err := resolve(c, dir, true)
		if err != nil {
			return "", err
		}
		dir = physical
	}
	next := path.Join(dir, e.LinkTarget)
	if path.IsAbs(e.LinkTarget) || !fs.ValidPath(next) {
		return "", errOutsideModule
	}
	return next, nil
}

// containsDotDot reports whether p has a ".." component.
func containsDotDot(p string) bool {
	for component := range strings.SplitSeq(p, "/") {
		if component == ".." {
			return true
		}
	}
	return false
}

// follow is [Client.lstat] which follows symbolic links, returning the path where it ended up.
func (c *Client) follow(op, name string) (string, *protocol.FlistEntry, error) {
	at := name
	for links := 0; ; links++ {
		e, err := c.lstat(op, at)
		if err != nil {
			return "", nil, renamed(err, name)
		}
		if !wireModeIsSymlink(e.Mode) {
			return at, e, nil
		}
		if links >= maxLinks {
			return "", nil, &fs.PathError{Op: op, Path: name, Err: errTooManyLinks}
		}
		if at, err = c.linkTarget(at, e); err != nil {
			return "", nil, &fs.PathError{Op: op, Path: name, Err: err}
		}
	}
}

// renamed makes a [*fs.PathError] speak of name, the path the caller asked about.
func renamed(err error, name string) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: name, Err: pathErr.Err}
	}
	return err
}

// errNotSent reports a requested file which the daemon did not send.
var errNotSent = errors.New("daemon could not send the file")

// request asks for the data of the wanted entry in the file list, returning once the daemon has started to send it.
func (s *session) request() error {
	// ITEM_TRANSFER requests the data and ITEM_MISSING_DATA says there is no local copy; below proto 29 the flags are not sent
	if err := protocol.WriteSelector(s.out, s.ndx, s.version, &protocol.Selector{Ndx: s.fileNdx, Iflags: protocol.ItemTransfer | protocol.ItemMissingData}); err != nil {
		return fmt.Errorf("write selector: %w", err)
	}
	// a null sum head: no blocks of our own, so the whole file comes back as literals
	if err := protocol.WriteSumHead(s.out, protocol.SumHead{}, s.version); err != nil {
		return fmt.Errorf("write sum head: %w", err)
	}
	// below protocol 30 a daemon which cannot send a file says nothing at all (MSG_NO_SEND came later), so end the phase along with the request: a bare NDX_DONE coming back first means there will be no file
	if s.version < 30 {
		if err := s.writePhaseNdx(); err != nil {
			return err
		}
		s.phaseSent = true
	}
	// the echo is encoded with the daemon's own NDX delta state
	echo, err := protocol.ReadSelector(s.in, s.recvNdx, s.version)
	if err != nil {
		var msg *mux.UnexpectedMsgError
		if errors.As(err, &msg) && msg.Code == mux.MsgNoSend {
			return s.mr.WithXferDiags(errNotSent)
		}
		return fmt.Errorf("read echoed selector: %w", err)
	}
	if echo.Ndx == protocol.NdxDone {
		return s.mr.WithXferDiags(errNotSent)
	}
	if echo.Ndx != s.fileNdx {
		return fmt.Errorf("daemon answered for file %d when asked for file %d", echo.Ndx, s.fileNdx)
	}
	if _, err := protocol.ReadSumHead(s.in, s.version); err != nil {
		return fmt.Errorf("read sum head: %w", err)
	}
	return nil
}

// finish completes the connection after the transfers: the NDX_DONE phase exchange, the stats, and the final goodbye (upstream generate_files phase loop, handle_stats, and read_final_goodbye).  Every NDX_DONE which the daemon will read comes before anything it answers has to be read, so they are written together and only then are the echoes and statistics read, which saves the round trips of taking them in turn.
func (s *session) finish() error {
	maxPhase := 1
	if s.version >= 29 {
		maxPhase = 2
	}
	// the generator writes one NDX_DONE per phase boundary plus the one that ends the daemon's selector loop, and then the first of the goodbye, which the daemon reads once it has written its statistics
	writes := maxPhase + 1
	if s.phaseSent {
		writes--
	}
	if s.version >= 24 {
		writes++
	}
	for range writes {
		if err := s.writePhaseNdx(); err != nil {
			return err
		}
	}
	// the daemon echoes each of the phase ones it consumes and writes one more after the loop
	for i := 0; i <= maxPhase; i++ {
		if err := s.readPhaseNdx(); err != nil {
			return err
		}
	}
	if err := s.readStats(); err != nil {
		return err
	}
	return s.finalGoodbye()
}

// writePhaseNdx writes one NDX_DONE to the daemon (compressed NDX from proto 30 on, a plain int32 below).
func (s *session) writePhaseNdx() error {
	if s.version >= 30 {
		return s.ndx.WriteNdx(s.out, protocol.NdxDone)
	}
	return protocol.WriteInt32(s.out, protocol.NdxDone)
}

// readPhaseNdx reads one echoed NDX_DONE from the daemon.
func (s *session) readPhaseNdx() error {
	sel, err := protocol.ReadSelector(s.in, s.recvNdx, s.version)
	if err != nil {
		return fmt.Errorf("read NDX_DONE: %w", err)
	}
	if sel.Ndx != protocol.NdxDone {
		return fmt.Errorf("expected NDX_DONE, got ndx %d", sel.Ndx)
	}
	return nil
}

// readStats consumes the daemon's transfer statistics (upstream handle_stats): three values always, five from proto 29 on; varlong30 from proto 30 on, longint before.
func (s *session) readStats() error {
	n := 3
	if s.version >= 29 {
		n = 5
	}
	for i := range n {
		var err error
		if s.version >= 30 {
			_, err = protocol.ReadVarlong(s.in, 3)
		} else {
			_, err = protocol.ReadLongInt(s.in)
		}
		if err != nil {
			return fmt.Errorf("read stat %d: %w", i, err)
		}
	}
	return nil
}

// finalGoodbye completes the final NDX_DONE exchange (upstream read_final_goodbye), whose first NDX_DONE [session.finish] has written: nothing is left below proto 31, and from there on the daemon echoes it and the second one goes out.
func (s *session) finalGoodbye() error {
	if s.version >= 31 {
		if err := s.readPhaseNdx(); err != nil {
			return err
		}
		return s.writePhaseNdx()
	}
	return nil
}

// end finishes a session whose answer is already in hand, so that a failure to say goodbye changes nothing, and drops the connection.
func (s *session) end() {
	_ = s.finish() // best effort, as above
	s.close()
}
