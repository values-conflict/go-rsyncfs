package rsyncfs

import (
	"fmt"
	"io/fs"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// Server represents an rsync daemon that serves one or more modules.
// Construct with NewServer.  A single Server handles multiple connections.
type Server struct {
	modules map[string]*ServerModule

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
}

// ServerModule wraps a backing filesystem with rsync module configuration.
type ServerModule struct {
	Name     string // module name
	Comment  string // displayed in #list
	FS       fs.FS  // backing filesystem
	ReadOnly bool   // true = reject push operations

	// AuthCallback verifies a username+challenge response for this module.
	// Returns the expected raw digest bytes, or an error to reject.
	// Nil means no authentication required for this module.
	// Matches rsync's per-module secrets file model.
	AuthCallback func(username string, challenge []byte) ([]byte, error)
}

// NewServer creates a new rsync daemon server with the provided modules.
// Returns an error if any two modules share the same name.
func NewServer(mods ...*ServerModule) (*Server, error) {
	modules := make(map[string]*ServerModule, len(mods))
	for _, m := range mods {
		if _, exists := modules[m.Name]; exists {
			return nil, fmt.Errorf("duplicate module name %q", m.Name)
		}
		modules[m.Name] = m
	}
	return &Server{modules: modules}, nil
}
