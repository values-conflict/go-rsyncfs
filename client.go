package rsyncfs

import (
	"io"
	"io/fs"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// Client is an rsync daemon seen as a filesystem.  It is configuration only: every operation dials its own connection (the protocol is one batch session per connection) and asks the daemon for no more than it needs, so a Client is safe for concurrent use.  Its zero-value fields use sensible defaults.
type Client struct {
	// Module is the rsync module name.  Empty string enables root mode,
	// with the daemon's modules as top-level directories.
	Module string

	// Greeting is sent to the server during the greeting exchange.
	// Zero-value fields are filled by [protocol.Greeting.ApplyDefaults].
	Greeting protocol.Greeting

	// AuthUser is the username for module authentication.  Empty string
	// means anonymous access.
	AuthUser string

	// AuthResponse computes the auth response hash given the negotiated
	// digest algorithm and the server's challenge (the text exactly as
	// sent, which is what gets hashed).  Returns raw hash bytes (base64
	// encoding is handled by the library).  Nil means anonymous access.
	// Use [PasswordAuth] for the standard flow.
	AuthResponse func(digest, challenge string) ([]byte, error)

	// LogSink, if set, receives every log-level control frame the daemon
	// emits except MSG_ERROR_XFER -- those are accumulated and attached to
	// the error of the operation instead.  It may be called concurrently
	// when the Client is used concurrently.  The code is a protocol/mux
	// message code, and the text is the wire payload verbatim (typically
	// already newline-terminated), so log it with `log.Print` or
	// `fmt.Fprint` rather than a `*ln` variant.
	LogSink func(code uint8, text string)

	// MaxListMemory is the memory which one file list may take, since a
	// daemon would otherwise choose it by sending entries without end: about
	// 256 bytes an entry, and the length of each name and link target.  A
	// list which would take more is an error.  Zero, or less, means
	// [DefaultMaxListMemory].
	MaxListMemory int64

	// Dial opens a connection to the daemon for one operation.  The module
	// argument is the target module, or "" for a module listing.  The
	// Client closes the connection when the operation is over.  A deadline
	// or cancellation, if wanted, is set up here.
	Dial func(module string) (io.ReadWriteCloser, error)
}

var (
	_ fs.FS         = (*Client)(nil)
	_ fs.ReadDirFS  = (*Client)(nil)
	_ fs.StatFS     = (*Client)(nil)
	_ fs.ReadLinkFS = (*Client)(nil)
)

// PasswordAuth returns an AuthResponse function that computes the standard rsync auth hash of password and challenge using the negotiated digest.  It serves both ends: a [ServerModule.AuthCallback] can use it to compute the response it expects.
func PasswordAuth(password string) func(digest, challenge string) ([]byte, error) {
	return func(digest, challenge string) ([]byte, error) {
		return protocol.AuthHash(digest, password, challenge)
	}
}
