package rsyncfs

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"unicode"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// Server represents an rsync daemon that serves one or more modules.
// Construct with NewServer.  A single Server handles multiple connections.
type Server struct {
	modules []*ServerModule // in listing order

	// Greeting is the greeting the server advertises on every connection.
	// Zero-value fields are filled by [protocol.Greeting.ApplyDefaults].
	Greeting protocol.Greeting

	// LogSink, if set, receives every log-level control frame the peer emits
	// except MSG_ERROR_XFER -- those are accumulated and attached to the
	// transfer error instead, so a truncated stream names the peer's actual
	// diagnostic.  Used for observability only; it does not affect the
	// transfer outcome.  The code is a protocol/mux message code (MsgInfo,
	// MsgError, MsgWarning, the sibling log codes); MsgNoop is not delivered.
	// The text is the wire payload verbatim (typically already
	// newline-terminated), so log it with `log.Print` or `fmt.Fprint` rather
	// than a `*ln` variant, which would add a second newline.
	LogSink func(code uint8, text string)

	// MaxBlockLength is the longest block length which a client may ask the Server to match its files against.  A client says it for itself, in the sum head of each file it has a copy of: protocols from 30 on do not allow more than 128KB, but older ones allow 512MB, and a transfer takes memory of about three times the length (never more than the file), however little the client sent to ask for it.  A request for a longer block is refused by name.  Zero, or less, means [DefaultMaxBlockLength].
	MaxBlockLength int
}

// DefaultMaxBlockLength is the longest block length which a [Server] takes from a client unless its MaxBlockLength says otherwise: 16MB.  That is far past what a client picks for itself, which is the square root of the size of the file (so less than this for any file below 256TB), and past what any protocol from 30 on can say, so only a client of an older protocol which was asked for blocks of this size (with --block-size) is refused.
const DefaultMaxBlockLength = 1 << 24

// maxBlockLength is the block length which the Server takes, as the wire holds it.
func (s *Server) maxBlockLength() int32 {
	if s.MaxBlockLength <= 0 {
		return DefaultMaxBlockLength
	}
	return int32(min(s.MaxBlockLength, math.MaxInt32))
}

// ServerModule wraps a backing filesystem with rsync module configuration.
type ServerModule struct {
	Name    string // module name
	Comment string // displayed in #list

	// FS is the filesystem served.  Paths chosen by clients are confined to it, including through its symbolic links, but an implementation such as [os.DirFS] does not defend against a link being swapped in while a request is running; prefer the filesystem of an [os.Root], though until Go opens the directories above a name for searching alone (https://go.dev/issue/81605) it cannot serve names below a directory which the server can search but not read.
	//
	// A file is sent as it is read, as far as the size its Stat reported when it was opened.
	FS fs.FS

	// ReadOnly records that pushes are to be refused as such.  Writing is not
	// supported yet, so they are refused either way.
	ReadOnly bool

	// AuthCallback authenticates a user for this module (matching rsync's
	// per-module secrets file model).  It returns the raw response expected
	// from username for the given challenge under the named digest, or an
	// error to reject; [PasswordAuth] computes the expected response from a
	// password.  Nil means no authentication is required for this module.
	// The callback may reject a digest it finds too weak, as upstream's "auth digest" setting does.
	AuthCallback func(username, digest, challenge string) ([]byte, error)
}

// NewServer creates a new rsync daemon server with the provided modules, which are listed to clients in the order given.  Returns an error for a module which is nil, has no filesystem, has a duplicate name, or has a name or comment which cannot appear on the wire.
func NewServer(mods ...*ServerModule) (*Server, error) {
	s := &Server{}
	for _, m := range mods {
		if m == nil {
			return nil, errors.New("nil module")
		}
		if !validModuleName(m.Name) {
			return nil, fmt.Errorf("invalid module name %q", m.Name)
		}
		// a comment ends the line of the listing which holds it, so one which holds a line break would add lines of its own to what clients read
		if strings.ContainsAny(m.Comment, "\r\n\x00") {
			return nil, fmt.Errorf("module %q has a comment with a line break or NUL", m.Name)
		}
		if m.FS == nil {
			return nil, fmt.Errorf("module %q has no filesystem", m.Name)
		}
		if s.module(m.Name) != nil {
			return nil, fmt.Errorf("duplicate module name %q", m.Name)
		}
		s.modules = append(s.modules, m)
	}
	return s, nil
}

// module returns the module called name, or nil.
func (s *Server) module(name string) *ServerModule {
	for _, m := range s.modules {
		if m.Name == name {
			return m
		}
	}
	return nil
}

// validModuleName reports whether name can be requested and listed: it is a single path element which the line-based handshake cannot mistake for anything else.
func validModuleName(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "/\\") && !strings.HasPrefix(name, "#") && !strings.HasPrefix(name, "@") &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}
