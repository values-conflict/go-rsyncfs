package protocol

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ReadGreeting reads a greeting line from r and parses it.
func ReadGreeting(r io.Reader) (*Greeting, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, fmt.Errorf("read greeting: %w", err)
	}
	return ParseGreeting(line)
}

// WriteGreeting writes a greeting line to w.
func WriteGreeting(w io.Writer, g Greeting) error {
	_, err := io.WriteString(w, g.String())
	return err
}

// maxLineLength bounds a peer-supplied handshake line or argument (upstream BIGPATHBUFLEN, the buffer both are read into).
const maxLineLength = 4096 + 1024

var errLineTooLong = errors.New("line too long")

// maxHandshakeLines bounds how many lines a peer may send before the one which is its answer: a message of the day, and the lines of a module listing which are not modules.  Each is bounded by maxLineLength, and none is kept, so this only ends a daemon which would otherwise keep a client reading for good.
const maxHandshakeLines = 64 * 1024

// readLine reads from r until a newline character is encountered.
// The returned string does not include the trailing newline.
func readLine(r io.Reader) (string, error) {
	var buf strings.Builder
	for {
		b, err := readOne(r)
		if err != nil {
			return "", err
		}
		if b == '\n' {
			break
		}
		if buf.Len() >= maxLineLength {
			return "", errLineTooLong
		}
		buf.WriteByte(b)
	}
	return buf.String(), nil
}

// writeLine writes s followed by a newline to w.
func writeLine(w io.Writer, s string) error {
	if _, err := io.WriteString(w, s); err != nil {
		return err
	}
	_, err := w.Write([]byte{'\n'})
	return err
}

// ReadModuleRequest reads the module name (#list or actual module).
func ReadModuleRequest(r io.Reader) (string, error) {
	return readLine(r)
}

// WriteModuleRequest writes a module name (#list or actual module) as a newline-terminated line.
func WriteModuleRequest(w io.Writer, moduleName string) error {
	return writeLine(w, moduleName)
}

// ModuleInfo holds the name and comment of a single rsync module.
type ModuleInfo struct {
	Name    string
	Comment string
}

// listingNameWidth is the least width of the name column of a module listing.
const listingNameWidth = 15

// listingRowSpace is the room a row of a module listing has in the buffer of the peers which read it, less the tab, newline, and NUL which they need as well.
const listingRowSpace = 5120 - 3

// WriteModuleList writes the tab-separated module listing followed by EXIT, as upstream's daemon does (.upstream/clientserver.c:1412-1444, `static void send_listing(int fd) ... }`).  The names are padded, by bytes, to 15, and from protocol 30 on to the longest name if that is more, unless a long comment would leave the row too long for the peer's buffer, when the name is padded only as far as the row has room for (and to 15 at the least).  For proto < 25, the EXIT terminator is omitted (connection close signals end).
func WriteModuleList(w io.Writer, modules []ModuleInfo, version int) error {
	width := listingNameWidth
	if version >= 30 {
		for _, m := range modules {
			width = max(width, len(m.Name))
		}
	}
	for _, m := range modules {
		pad := listingNameWidth
		if len(m.Comment) < listingRowSpace-listingNameWidth {
			pad = min(width, listingRowSpace-len(m.Comment))
		}
		// not a "%-*s", which counts runes where the daemon counts bytes
		line := m.Name + strings.Repeat(" ", max(0, pad-len(m.Name))) + "\t" + m.Comment + "\n"
		if _, err := io.WriteString(w, line); err != nil {
			return err
		}
	}
	if version >= 25 {
		_, err := io.WriteString(w, "@RSYNCD: EXIT\n")
		return err
	}
	return nil
}

// ReadAuthChallenge reads the server's response to a module request and returns the auth challenge, as the text to be hashed.  It returns "" if the server sends @RSYNCD: OK (authenticated or no auth required), and an error for an @ERROR: line or an @RSYNCD: EXIT.
//
// Lines that are none of the above are MOTD (or module-listing) lines the daemon may interleave before the answer; the upstream client reads and drops them (start_inband_exchange's response loop), so this skips them and keeps reading.
func ReadAuthChallenge(r io.Reader) (string, error) {
	for range maxHandshakeLines {
		line, err := readLine(r)
		if err != nil {
			return "", err
		}

		if err := ParseError(line); err != nil {
			return "", err
		}

		if strings.HasPrefix(line, "@RSYNCD: OK") {
			return "", nil
		}

		if strings.HasPrefix(line, "@RSYNCD: EXIT") {
			return "", fmt.Errorf("server exited the module connection: %s", line)
		}

		if challenge, ok := strings.CutPrefix(line, "@RSYNCD: AUTHREQD "); ok {
			if challenge = strings.TrimSpace(challenge); challenge == "" {
				return "", errors.New("empty auth challenge")
			}
			return challenge, nil
		}

		// MOTD line: skip and read the next response
	}
	return "", errors.New("too many lines before the server's answer")
}

// WriteAuthChallenge writes an AUTHREQD line carrying challenge verbatim; see [NewAuthChallenge].
func WriteAuthChallenge(w io.Writer, challenge string) error {
	_, err := fmt.Fprintf(w, "@RSYNCD: AUTHREQD %s\n", challenge)
	return err
}

// WriteAuthOK writes the @RSYNCD: OK response.
func WriteAuthOK(w io.Writer) error {
	_, err := io.WriteString(w, "@RSYNCD: OK\n")
	return err
}

// ReadAuthResponse reads the username and the digest from the client, whose wire form is unpadded base64.
func ReadAuthResponse(r io.Reader) (username string, digest []byte, err error) {
	line, err := readLine(r)
	if err != nil {
		return "", nil, err
	}

	username, encoded, ok := strings.Cut(line, " ")
	if !ok {
		return "", nil, fmt.Errorf("invalid auth response format: %s", line)
	}

	digest, err = base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return "", nil, fmt.Errorf("decode auth digest: %w", err)
	}
	return username, digest, nil
}

// WriteAuthResponse writes the username and digest to the server, the digest as unpadded base64 (upstream compares the text, so padding would be a mismatch).
func WriteAuthResponse(w io.Writer, username string, digest []byte) error {
	_, err := fmt.Fprintf(w, "%s %s\n", username, base64.RawStdEncoding.EncodeToString(digest))
	return err
}

// ReadCompatFlags reads the compat flags varint from r (proto >= 30).
// Returns 0 for proto < 30.
func ReadCompatFlags(r io.Reader, version int) (int, error) {
	if version < 30 {
		return 0, nil
	}
	v, err := ReadVarint(r)
	if err != nil {
		return 0, err
	}
	return int(v), nil
}

// WriteCompatFlags writes the compat flags varint to w (proto >= 30).
// No-op for proto < 30.
func WriteCompatFlags(w io.Writer, flags int, version int) error {
	if version < 30 {
		return nil
	}
	return WriteVarint(w, int32(flags))
}

// Algorithms holds the negotiated result for both algorithm categories.
type Algorithms struct {
	Checksum string // e.g. "md5"
	Compress string // e.g. "zlib" (empty if compression not negotiated)
}

// DefaultAlgorithms returns the default algorithms for the given protocol version without any wire exchange.  Checksum is "md5" (proto >= 30) or "md4" (proto < 30); compression is always "zlib".  No data is sent or received.
func DefaultAlgorithms(version int) Algorithms {
	checksum := "md4"
	if version >= 30 {
		checksum = "md5"
	}
	return Algorithms{Checksum: checksum, Compress: "zlib"}
}

// NegotiateAlgorithms performs the full vstring exchange for both checksums and compression in a single call.  Both sides send their lists before reading the peer's lists to avoid deadlock.  Each side picks its own most-preferred algorithm that also appears in the peer's list (not the client's first acceptable choice).  When both sides emit their list in table (strongest-first) order, they converge on the strongest mutual choice; a peer that front-loads a weaker name only desyncs itself.
//
// Either list may be nil, for a side which was told its algorithm and so exchanges nothing for it.  myCompressions is only used when compression is enabled.
func NegotiateAlgorithms(rw io.ReadWriter, myChecksums []string, myCompressions []string) (Algorithms, error) {
	// send our lists first to avoid deadlock
	mine := [2][]string{myChecksums, myCompressions}
	for i, name := range [2]string{"checksum", "compression"} {
		if len(mine[i]) == 0 {
			continue
		}
		if err := WriteVstring(rw, strings.Join(mine[i], " ")); err != nil {
			return Algorithms{}, fmt.Errorf("send %s list: %w", name, err)
		}
	}

	// read peer's lists
	var picked [2]string
	for i, name := range [2]string{"checksum", "compression"} {
		if len(mine[i]) == 0 {
			continue
		}
		theirs, err := ReadVstring(rw)
		if err != nil {
			return Algorithms{}, fmt.Errorf("read peer %s list: %w", name, err)
		}
		picked[i] = pickOne(mine[i], theirs)
	}

	return Algorithms{Checksum: picked[0], Compress: picked[1]}, nil
}

// pickOne picks the first algorithm in myAlgos that also appears in peerList.
// peerList is a space-separated string of algorithm names.
func pickOne(myAlgos []string, peerList string) string {
	peerSet := make(map[string]struct{})
	for _, a := range strings.Fields(peerList) {
		peerSet[a] = struct{}{}
	}
	for _, a := range myAlgos {
		if _, ok := peerSet[a]; ok {
			return a
		}
	}
	return ""
}

// ReadChecksumSeed reads the 4-byte LE checksum seed.
func ReadChecksumSeed(r io.Reader) (int32, error) {
	return ReadInt32(r)
}

// WriteChecksumSeed writes the 4-byte LE checksum seed.
func WriteChecksumSeed(w io.Writer, seed int32) error {
	return WriteInt32(w, seed)
}

// ParseError checks if line is an @ERROR: response.  Returns nil if not an error line, or an error with the message text otherwise.
func ParseError(line string) error {
	msg, ok := strings.CutPrefix(line, "@ERROR: ")
	if !ok {
		return nil
	}
	return errors.New(msg)
}

// WriteError writes an @ERROR: line to w.
func WriteError(w io.Writer, msg string) error {
	_, err := io.WriteString(w, fmt.Sprintf("@ERROR: %s\n", msg))
	return err
}

// ExchangeVersion performs the binary version exchange used by SSH/rsh transport.  Sends our version, reads remote version, returns the negotiated version (lower of the two).
func ExchangeVersion(rw io.ReadWriter, ourVersion int) (int, error) {
	if err := WriteInt32(rw, int32(ourVersion)); err != nil {
		return 0, fmt.Errorf("write version: %w", err)
	}
	theirVersion, err := ReadInt32(rw)
	if err != nil {
		return 0, fmt.Errorf("read version: %w", err)
	}
	if ourVersion < int(theirVersion) {
		return ourVersion, nil
	}
	return int(theirVersion), nil
}
