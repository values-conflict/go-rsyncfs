package rsyncfs

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/values-conflict/go-rsyncfs/protocol"
	"github.com/values-conflict/go-rsyncfs/protocol/mux"
)

// HandleConnection runs the full rsync daemon protocol on a single connection, sequentially: the pre-transfer handshake (greeting, module selection, auth, arguments, compat flags, algorithm negotiation, checksum seed), then the transfer phase.
//
// The rw is the underlying transport (TCP socket, pipe, etc).  The call blocks until the connection is complete; it returns nil for clean disconnects and #list requests, or an error that aborted the protocol.  A request asking for something which is not supported is refused with a message naming it, and that refusal is also returned.
//
// A conversation which fails after the handshake ends as upstream's does: from protocol 31 (outside the final goodbye) the client is told the exit status, and the call does not return until the client has answered or hung up, so that closing rw does not reset a connection with the client's last requests unread.  Where a client does neither, a deadline which the caller sets on rw ends the wait.  Any other failure returns after a delay of 100 ms, which gives a client the time to finish with its own status before the connection is closed under it.
func (s *Server) HandleConnection(rw io.ReadWriter) error {
	conn := &countingConn{rw: rw}
	result, err := s.doHandshake(conn)
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return s.doServerSender(conn, result)
}

// handshakeResult carries the negotiated state out of doHandshake and into the transfer phase.
type handshakeResult struct {
	module *ServerModule
	req    *request
	ver    int

	// varint is upstream xfer_flags_as_varint (CF_VARINT_FLIST_FLAGS
	// negotiated).
	varint bool
	// seedFix is upstream proper_seed_order (CF_CHKSUM_SEED_FIX
	// negotiated).
	seedFix bool
	// safeFlist is upstream use_safe_inc_flist.
	safeFlist bool
	// id0Names is upstream xmit_id0_names (CF_ID0_NAMES negotiated).
	id0Names bool

	checksum string // negotiated strong-hash name
	seed     int32

	// outMw is the mux writer started in doHandshake for proto < 23,
	// where upstream muxes the daemon's output in rsync_module before
	// setup_protocol writes the seed.  Nil from proto 23 on, where the
	// mux starts in doServerSender (upstream start_server) after the
	// seed.
	outMw *mux.Writer
}

// doHandshake runs the pre-transfer handshake in raw (unmultiplexed) I/O:
// greeting exchange, module selection, authentication, argument transmission, compat flags, algorithm negotiation, and the checksum seed (upstream start_server + clientserver.c).  It returns a nil result for clean disconnects and #list requests.
func (s *Server) doHandshake(rw io.ReadWriter) (*handshakeResult, error) {
	// greeting exchange -- copy s.Greeting so the (shared, reusable) Server is not mutated by the defaults fill
	greeting := s.Greeting
	greeting.ApplyDefaults()
	if err := protocol.WriteGreeting(rw, greeting); err != nil {
		return nil, fmt.Errorf("write greeting: %w", err)
	}
	clientGreeting, err := protocol.ReadGreeting(rw)
	if err != nil {
		_ = protocol.WriteError(rw, "invalid greeting") // best effort; we are failing anyway
		return nil, fmt.Errorf("read client greeting: %w", err)
	}
	version, _, digest, err := protocol.Negotiate(*clientGreeting, greeting)
	if err != nil {
		_ = protocol.WriteError(rw, "protocol version negotiation failed")
		return nil, fmt.Errorf("negotiate version: %w", err)
	}

	// module selection
	moduleName, err := protocol.ReadModuleRequest(rw)
	if arg, ok := strings.CutPrefix(moduleName, earlyInputCmd); ok && err == nil {
		// a client run with --early-input sends its file ahead of the module line, and a daemon with no "early exec" to hand it to reads it and goes on (upstream start_daemon_session)
		n := cLong(arg)
		if n <= 0 || n > maxEarlyInput {
			_ = protocol.WriteError(rw, "invalid early_input length")
			return nil, fmt.Errorf("invalid early_input length %q", arg)
		}
		if _, err := io.CopyN(io.Discard, rw, n); err != nil {
			return nil, fmt.Errorf("read early input: %w", err)
		}
		moduleName, err = protocol.ReadModuleRequest(rw)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil // clean disconnect
		}
		return nil, fmt.Errorf("read module request: %w", err)
	}
	if moduleName == "#list" || moduleName == "" {
		modules := make([]protocol.ModuleInfo, len(s.modules))
		for i, m := range s.modules {
			modules[i] = protocol.ModuleInfo{Name: m.Name, Comment: m.Comment}
		}
		if err := protocol.WriteModuleList(rw, modules, version); err != nil {
			return nil, fmt.Errorf("write module list: %w", err)
		}
		return nil, nil
	}
	// #list is the one command a daemon knows, and any other line which starts with # is not a module name
	if strings.HasPrefix(moduleName, "#") {
		_ = protocol.WriteError(rw, "Unknown command '"+moduleName+"'")
		return nil, fmt.Errorf("unknown command %q", moduleName)
	}
	selected := s.module(moduleName)
	if selected == nil {
		_ = protocol.WriteError(rw, "Unknown module '"+moduleName+"'")
		return nil, fmt.Errorf("unknown module %q", moduleName)
	}
	// upstream chdirs into the module path before the binary phase; a missing root is an @ERROR at this point
	root, err := selected.FS.Open(".")
	if err != nil {
		_ = protocol.WriteError(rw, "chdir failed")
		return nil, fmt.Errorf("module %q root inaccessible: %w", moduleName, err)
	}
	_ = root.Close() // only opened to see that it can be

	// authentication
	if selected.AuthCallback != nil {
		if err := authenticate(rw, selected, digest); err != nil {
			_ = protocol.WriteError(rw, "auth failed on module "+selected.Name)
			return nil, err
		}
	}
	if err := protocol.WriteAuthOK(rw); err != nil {
		return nil, fmt.Errorf("write auth ok: %w", err)
	}

	// argument transmission
	req := &request{}
	args, err := protocol.ReadArgs(rw, version)
	if err != nil {
		return nil, fmt.Errorf("read arguments: %w", err)
	}
	req.parse(args)
	if req.protectArgs {
		// the rest follows null-delimited at every version, led by a placeholder program name (upstream send_protected_args)
		more, err := protocol.ReadArgs(rw, 30)
		if err != nil {
			return nil, fmt.Errorf("read protected arguments: %w", err)
		}
		if len(more) > 0 {
			req.parse(more[1:])
		}
	}

	// compat flags (proto >= 30)
	var compatFlags int
	if version >= 30 {
		compatFlags = protocol.ResolveCompatFlags(serverCapabilities(), req.clientInfo)
		if err := protocol.WriteCompatFlags(rw, compatFlags, version); err != nil {
			return nil, fmt.Errorf("write compat flags: %w", err)
		}
	}

	// algorithm negotiation -- happens only when CF_VARINT_FLIST_FLAGS is negotiated (upstream do_negotiated_strings); otherwise both sides default to md5 (proto >= 30) or md4 before
	checksum := protocol.DefaultAlgorithms(version).Checksum
	if compatFlags&protocol.CompatVarintFlistFlags != 0 {
		checksums := protocol.SupportedChecksums()
		if req.checksumChoice {
			checksums = nil
		}
		// compression is refused later, but its list still has to be exchanged to get that far
		var compressions []string
		if req.compress && !req.compressChoice {
			compressions = []string{"zlib"}
		}
		algos, err := protocol.NegotiateAlgorithms(rw, checksums, compressions)
		if err != nil {
			return nil, fmt.Errorf("negotiate algorithms: %w", err)
		}
		if checksums != nil {
			if checksum = algos.Checksum; checksum == "" {
				return nil, errors.New("no checksum algorithm in common with the client")
			}
		}
	}

	// checksum seed -- the daemon generates it and sends it on every protocol version (upstream setup_protocol writes it unconditionally), unless the client chose it
	seed := req.checksumSeed
	if seed == 0 {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, fmt.Errorf("generate checksum seed: %w", err)
		}
		if seed = int32(binary.LittleEndian.Uint32(b[:])); seed == 0 {
			seed = int32(time.Now().Unix()) // a zero seed is left out of the block sums
		}
	}
	// the daemon's output multiplexing starts right after argument parsing (upstream io_start_multiplex_out in rsync_module), so for proto < 23 the seed is already framed; for proto 23 and up the switch happens in start_server after setup_protocol, so the seed stays plain bytes there
	seedWriter := io.Writer(rw)
	var outMw *mux.Writer
	if version < 23 {
		outMw = mux.NewWriter(rw)
		seedWriter = outMw
	}
	if err := protocol.WriteChecksumSeed(seedWriter, seed); err != nil {
		return nil, fmt.Errorf("write checksum seed: %w", err)
	}

	return &handshakeResult{
		module:    selected,
		req:       req,
		ver:       version,
		varint:    compatFlags&protocol.CompatVarintFlistFlags != 0,
		seedFix:   compatFlags&protocol.CompatChksumSeedFix != 0,
		safeFlist: compatFlags&protocol.CompatSafeFlist != 0 || version >= 31,
		id0Names:  compatFlags&protocol.CompatId0Names != 0,
		checksum:  checksum,
		seed:      seed,
		outMw:     outMw,
	}, nil
}

// serverCapabilities returns the compat flag bits this server supports, mirroring the daemon's setup in compat.c.  CF_INC_RECURSE is omitted (this server never walks incrementally), CF_ID0_NAMES is omitted (id 0's name is not resolvable here), CF_SYMLINK_ICONV is omitted (no iconv support), and CF_INPLACE_PARTIAL_DIR is omitted (no partial-dir support).
func serverCapabilities() int {
	return protocol.CompatSymlinkTimes |
		protocol.CompatSafeFlist |
		protocol.CompatAvoidXattrOptim |
		protocol.CompatChksumSeedFix |
		protocol.CompatVarintFlistFlags
}

// authenticate runs the challenge/response exchange for mod using the negotiated auth digest (upstream auth_server).
func authenticate(rw io.ReadWriter, mod *ServerModule, digest string) error {
	if digest == "" {
		return errors.New("client supports none of our auth digests")
	}
	challenge, err := protocol.NewAuthChallenge()
	if err != nil {
		return fmt.Errorf("generate challenge: %w", err)
	}
	if err := protocol.WriteAuthChallenge(rw, challenge); err != nil {
		return fmt.Errorf("write auth challenge: %w", err)
	}
	username, response, err := protocol.ReadAuthResponse(rw)
	if err != nil {
		return fmt.Errorf("read auth response: %w", err)
	}
	expected, err := mod.AuthCallback(username, digest, challenge)
	if err != nil {
		return fmt.Errorf("authentication failed for user %q: %w", username, err)
	}
	// an empty expectation must never match an empty response
	if len(expected) == 0 || subtle.ConstantTimeCompare(response, expected) != 1 {
		return fmt.Errorf("authentication failed for user %q", username)
	}
	return nil
}

// earlyInputCmd starts the line with which a client run with --early-input announces its file, as in "#early_input=13".
const earlyInputCmd = "#early_input="

// maxEarlyInput is the most that file may hold, upstream's BIGPATHBUFLEN.
const maxEarlyInput = 5120

// cLong reads the number at the start of s as C's strtol(s, NULL, 10) does: after any white space, an optional sign and then digits, up to the first character which is not one, and 0 where there are none.  A number too large for an int64 is as large as one can be, which is all a bound needs to see.
func cLong(s string) int64 {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	end := 0
	if s != "" && (s[0] == '+' || s[0] == '-') {
		end = 1
	}
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	n, _ := strconv.ParseInt(strings.TrimPrefix(s[:end], "+"), 10, 64) // the limit it overflowed, or 0 where there were no digits
	return n
}
