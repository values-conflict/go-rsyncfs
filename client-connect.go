package rsyncfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// clientInfo is the subprotocol feature string the client advertises in the -e option for proto >= 30 (upstream maybe_add_e_option in options.c).  It mirrors the upstream client minus the features this client does not implement: 'i' (incremental file list), 'L' (symlink time-setting), 's' (symlink iconv), 'I' (inplace partial dir), and 'u' (id-0 name map).
const clientInfo = ".fxCv"

// maxAuthRounds is how many challenges a daemon may send before it has to say whether the module is ours.
const maxAuthRounds = 3

// query says what one connection asks the daemon to list.
type query struct {
	path     string // within the module, "." for its root
	contents bool   // the directory's contents, rather than the entry itself
}

// firstDirsVersion is the first protocol whose daemons can all be asked for a directory without recursion (-d).  Older ones are asked for recursion limited by a filter rule (see shallowRule).
const firstDirsVersion = 29

// args builds the command line which asks for q (upstream server_options for a metadata-preserving pull): -l (symlinks), -o (owner), -g (group), -D (devices and specials), -t (times), -p (perms), -H (hard links), and either -d or -r.  When byRules is set the whole module is asked for, and [query.rules] say what is wanted of it.  -v is deliberately omitted so the daemon stays quiet on the multiplexed message channel.
func (q query) args(module string, version int, byRules bool) ([]string, error) {
	options := "-logDtpH"
	if version >= firstDirsVersion && !byRules {
		options += "d"
	} else {
		options += "r"
	}
	if version >= 30 {
		options += "e" + clientInfo
	}
	if byRules {
		return []string{"--server", "--sender", options, ".", module + "/"}, nil
	}
	// below proto 30 the arguments are newline-delimited
	if strings.ContainsRune(q.path, 0) || version < 30 && strings.ContainsRune(q.path, '\n') {
		return nil, fs.ErrInvalid
	}
	path := q.path
	if q.contents {
		path += "/"
	}
	if q.path == "." {
		path = ""
	}
	// a daemon strips the module name and would then take a leading "-" for an option; releases from 3.0 on keep a leading "./" through that (for older ones see [query.needsRules])
	if strings.HasPrefix(path, "-") {
		path = "./" + path
	}
	return []string{"--server", "--sender", options, ".", module + "/" + escapePattern(path, module)}, nil
}

// escapePattern writes a literal path so that the daemon, which treats its path arguments as wildcard patterns, matches only that path.  Bracket expressions mean the same to every version of upstream, unlike backslash escapes, which only newer daemons remove from a name without wildcards.  A space which would read as the separator of an old-style multiple-path argument is bracketed too.
func escapePattern(path, module string) string {
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		switch c := path[i]; {
		case c == '*', c == '?', c == '[':
			b.Write([]byte{'[', c, ']'})
		case c == '\\':
			b.WriteString(`[\\]`)
		case c == ' ' && strings.HasPrefix(path[i+1:], module+"/"):
			b.WriteString("[ ]")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// session is the state of one connection, from the handshake to the final goodbye.
type session struct {
	conn io.ReadWriteCloser
	out  io.Writer // client -> daemon: the raw conn for proto < 30, the mux writer from there on
	in   io.Reader // daemon -> client: always muxed in a module session
	mr   *mux.Reader
	mw   *mux.Writer // nil for proto < 30

	version     int
	digest      string // negotiated auth digest
	checksum    string // negotiated strong checksum
	seed        int32
	varintFlist bool // CF_VARINT_FLIST_FLAGS negotiated
	id0Names    bool // CF_ID0_NAMES negotiated
	compatFlags int  // as sent by the daemon

	// upstream keeps the NDX delta states of the two directions separate
	ndx, recvNdx *protocol.NdxState

	// oldRelease marks a daemon whose greeting shows it to predate rsync 3.0: a bare version, with no digest list
	oldRelease bool
	// byRules marks a request made through filter rules (see [query.needsRules])
	byRules bool
	// listed is the number of entries in the file list as the daemon sent it
	listed int
	// maxList is the memory one file list may take, or zero (or less) for [DefaultMaxListMemory]
	maxList int64
	// fileNdx is the file list index of the entry whose data may be requested
	fileNdx int32

	// phaseSent records that the first phase marker already went out with a file request
	phaseSent bool
}

// dial opens a connection and runs the part of the handshake common to every request: the greeting exchange.
func (c *Client) dial(module string) (*session, error) {
	if c.Dial == nil {
		return nil, errors.New("rsyncfs: Client.Dial is not set")
	}
	conn, err := c.Dial(module)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	s := &session{conn: conn, out: conn, ndx: &protocol.NdxState{}, recvNdx: &protocol.NdxState{}, maxList: c.MaxListMemory}

	greeting := c.Greeting
	greeting.ApplyDefaults()
	// both sides write their greeting before reading the peer's (upstream exchange_protocols)
	if err := protocol.WriteGreeting(conn, greeting); err != nil {
		s.close()
		return nil, fmt.Errorf("write greeting: %w", err)
	}
	theirs, err := protocol.ReadGreeting(conn)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("read server greeting: %w", err)
	}
	if s.version, _, s.digest, err = protocol.Negotiate(greeting, *theirs); err != nil {
		s.close()
		return nil, fmt.Errorf("negotiate protocol version: %w", err)
	}
	s.oldRelease = theirs.Version < 30 && len(theirs.Digests) == 0
	return s, nil
}

// connect dials the client's module and sends the request for q, leaving the session ready for the file list to be read.
func (c *Client) connect(q query) (*session, error) {
	if !validModuleName(c.Module) {
		return nil, fmt.Errorf("invalid module name %q: %w", c.Module, fs.ErrInvalid)
	}
	s, err := c.dial(c.Module)
	if err != nil {
		return nil, err
	}
	if err := c.handshake(s, q); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// handshake runs the rest of the pre-transfer handshake: module selection, authentication, argument transmission, compat flags, algorithm negotiation, checksum seed, and filter list.
func (c *Client) handshake(s *session, q query) error {
	if err := protocol.WriteModuleRequest(s.conn, c.Module); err != nil {
		return fmt.Errorf("send module request: %w", err)
	}
	// the server answers the module line with a challenge (AUTHREQD), OK, or @ERROR, and the upstream client loops on the response
	for rounds := 0; ; rounds++ {
		challenge, err := protocol.ReadAuthChallenge(s.conn)
		if err != nil {
			if strings.HasPrefix(err.Error(), "Unknown module") {
				return errors.Join(fs.ErrNotExist, err)
			}
			return fmt.Errorf("read server response: %w", err)
		}
		if challenge == "" { // @RSYNCD: OK
			break
		}
		// a daemon asks once, and answers a wrong response with an error: one which keeps asking is only collecting what the password hashes to for challenges of its choosing
		if rounds >= maxAuthRounds {
			return errors.New("server asked for authentication repeatedly")
		}
		if c.AuthUser == "" || c.AuthResponse == nil {
			return fmt.Errorf("server requires authentication but AuthUser/AuthResponse are not set: %w", fs.ErrPermission)
		}
		response, err := c.AuthResponse(s.digest, challenge)
		if err != nil {
			return fmt.Errorf("compute auth response: %w", err)
		}
		if err := protocol.WriteAuthResponse(s.conn, c.AuthUser, response); err != nil {
			return fmt.Errorf("send auth response: %w", err)
		}
	}

	s.byRules = q.needsRules(s.oldRelease)
	args, err := q.args(c.Module, s.version, s.byRules)
	if err != nil {
		return err
	}
	if err := protocol.WriteArgs(s.conn, args, s.version); err != nil {
		return fmt.Errorf("send arguments: %w", err)
	}

	s.checksum = protocol.DefaultAlgorithms(s.version).Checksum
	if s.version >= 30 {
		flags, err := protocol.ReadCompatFlags(s.conn, s.version)
		if err != nil {
			return fmt.Errorf("read compat flags: %w", err)
		}
		s.compatFlags = flags
		s.varintFlist = flags&protocol.CompatVarintFlistFlags != 0
		s.id0Names = flags&protocol.CompatId0Names != 0
		if s.varintFlist {
			algos, err := protocol.NegotiateAlgorithms(s.conn, protocol.SupportedChecksums(), nil)
			if err != nil {
				return fmt.Errorf("negotiate algorithms: %w", err)
			}
			if s.checksum = algos.Checksum; s.checksum == "" {
				return errors.New("no checksum algorithm in common with the server")
			}
		}
	}

	// the daemon's output is muxed on every supported protocol version, but below proto 23 the switch comes before the seed (upstream rsync_module) and after it from there on (start_server); the client's output is only framed from proto 30 on (client_run)
	s.mr = mux.NewReader(s.conn)
	s.mr.LogSink = c.LogSink
	seedReader := io.Reader(s.conn)
	if s.version < 23 {
		seedReader = s.mr
	}
	if s.seed, err = protocol.ReadChecksumSeed(seedReader); err != nil {
		return fmt.Errorf("read checksum seed: %w", err)
	}
	flush := func() error { return nil }
	if s.version >= 30 {
		s.mw = mux.NewWriter(s.conn)
		s.out = s.mw
		flush = s.mw.Flush
	}
	// push pending output to the wire before each read, so that nothing sits buffered while we wait for an answer to it
	s.in = &flushBeforeRead{inner: s.mr, flush: flush}

	var filters []string
	switch {
	case s.byRules:
		filters = q.rules()
	case s.version < firstDirsVersion:
		filters = []string{"- " + shallowRule}
	}
	for _, rule := range filters {
		if err := protocol.WriteInt32(s.out, int32(len(rule))); err != nil {
			return fmt.Errorf("send filter list: %w", err)
		}
		if _, err := io.WriteString(s.out, rule); err != nil {
			return fmt.Errorf("send filter list: %w", err)
		}
	}
	if err := protocol.WriteInt32(s.out, 0); err != nil {
		return fmt.Errorf("send filter list: %w", err)
	}
	return nil
}

// close drops the connection.
func (s *session) close() {
	if s.mw != nil {
		_ = s.mw.Flush() // the daemon's goodbye reads should see our last NDX_DONE rather than an early EOF
	}
	_ = s.conn.Close() // everything we wanted has already been read, or never will be
}
