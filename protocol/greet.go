package protocol

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Greeting represents the rsync daemon greeting exchange information.
type Greeting struct {
	Version     int
	SubProtocol byte
	Digests     []string // supported auth digest algorithms in preference order
}

// ParseGreeting parses a raw greeting line from an rsync server or client.
// Format: "@RSYNCD: <version>[.<subprotocol>] [<digests>...]\n"
//
// The subprotocol is optional below version 30 (old clients send a bare version); a missing subprotocol on version 30 or above is a protocol error, matching exchange_protocols in clientserver.c.
func ParseGreeting(line string) (*Greeting, error) {
	line = strings.TrimSpace(line)

	afterPrefix, ok := strings.CutPrefix(line, "@RSYNCD:")
	if !ok {
		return nil, fmt.Errorf("invalid greeting prefix: %s", line)
	}

	parts := strings.Fields(afterPrefix)
	if len(parts) < 1 {
		return nil, fmt.Errorf("greeting missing version information")
	}

	// parse version and optional subprotocol (e.g., "32.0" or "27")
	verMajor, verMinor, hasSub := strings.Cut(parts[0], ".")
	version, err := strconv.Atoi(verMajor)
	if err != nil {
		return nil, fmt.Errorf("invalid protocol version: %w", err)
	}

	var subProtocol byte
	if hasSub {
		if len(verMinor) != 1 || verMinor[0] < '0' || verMinor[0] > '9' {
			return nil, fmt.Errorf("invalid subprotocol format: %s", verMinor)
		}
		subProtocol = verMinor[0] - '0'
	} else if version >= 30 {
		return nil, fmt.Errorf("protocol version %d omitted the subprotocol value", version)
	}

	var digests []string
	if len(parts) > 1 {
		digests = parts[1:]
	}

	return &Greeting{
		Version:     version,
		SubProtocol: subProtocol,
		Digests:     digests,
	}, nil
}

// ApplyDefaults fills in missing fields with sensible defaults:
// version [CurrentProtocolVersion], subprotocol 0, digests from [SupportedAuthDigests].
func (g *Greeting) ApplyDefaults() {
	if g.Version == 0 {
		g.Version = CurrentProtocolVersion
		g.SubProtocol = 0
	}
	if len(g.Digests) == 0 {
		g.Digests = SupportedAuthDigests()
	}
}

// String formats the greeting back to the wire format.
func (g *Greeting) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "@RSYNCD: %d.%d", g.Version, g.SubProtocol)
	if len(g.Digests) > 0 {
		sb.WriteByte(' ')
		sb.WriteString(strings.Join(g.Digests, " "))
	}
	sb.WriteByte('\n')
	return sb.String()
}

// Negotiate picks the best common version and digest between two greetings.
//
// Digest negotiation follows upstream rsync exactly:
//
//	"Each side sends their list of valid names to the other side and then both sides pick the first name in the client's list that is also in the server's list."
//
// (compat.c:send_negotiate_str)
//
// The caller must pass the client's greeting first and the server's greeting second, regardless of which side is calling.
func Negotiate(client, server Greeting) (version int, subProtocol byte, digest string, err error) {
	// version negotiation matches upstream rsync's exchange_protocols logic
	if client.Version > server.Version {
		version = server.Version
		subProtocol = server.SubProtocol
		if server.SubProtocol != 0 {
			version--
			subProtocol = 0 // downgrade to stable version of the lower protocol
		}
	} else if client.Version == server.Version {
		version = client.Version
		subProtocol = client.SubProtocol
		if client.SubProtocol != server.SubProtocol {
			version--
			subProtocol = 0 // downgrade to stable version of the lower protocol
		}
	} else { // client.Version < server.Version
		// if we are the older version and have a non-zero subprotocol, downgrade by one
		version = client.Version
		subProtocol = client.SubProtocol
		if client.SubProtocol != 0 {
			version--
			subProtocol = 0 // downgrade to stable version of the lower protocol
		}
	}

	if version < MinProtocolVersion {
		return 0, 0, "", fmt.Errorf("negotiated protocol version %d is too low (min %d)", version, MinProtocolVersion)
	}

	// a side which sent no list gets the protocol's historical default (upstream negotiate_daemon_auth)
	if len(client.Digests) == 0 || len(server.Digests) == 0 {
		if version >= 30 {
			return version, subProtocol, "md5", nil
		}
		return version, subProtocol, DigestLegacyMD4, nil
	}

	// otherwise the client's preference wins: the first algorithm in the client's list which also appears in the server's; with nothing in common the digest is empty, which only matters if authentication is then required
	for _, cd := range client.Digests {
		if slices.Contains(server.Digests, cd) {
			return version, subProtocol, cd, nil
		}
	}
	return version, subProtocol, "", nil
}
