# API Design

Exported surface of the final go-rsyncfs library.  Designed from the protocol reference in [protocol.md](protocol.md), not from the current implementation.

## Package layout

```
rsyncfs/                   -- root package: Client, Server, FS integration
  client.go                -- Client configuration
  client-connect.go        -- dialing and the handshake
  client-open.go           -- the fs.FS methods
  client-list.go           -- file lists, requests, and the end of a session
  client-file.go           -- file info, streaming file data, directories
  client-root.go           -- root mode
  client-rules.go          -- requests which old daemons can only be asked through filter rules
  client-send.go           -- push / send-side (future writability)
  paths.go                 -- confined symbolic link resolution
  server.go                -- Server, ServerModule
  server-request.go        -- interpretation of the client's arguments
  server-paths.go          -- requested paths, wildcards, symlink confinement
  server-wildmatch.go      -- wildmatch, rsync's own wildcard matching
  server-flist.go          -- file list construction and sending
  server-handshake.go      -- HandleConnection(), handshake logic
  server-send.go           -- Daemon sender: file list, selector loop
  server-match.go          -- block checksums and delta generation
  server-window.go         -- the file being sent, buffered only around the matcher
  server-stats.go          -- statistics exchange
  server-stat_*.go         -- ownership and device numbers of the files served
  server-recv.go           -- Daemon receiver: accept pushed files (future)
  pipe.go                  -- BufPipe(), bounded in-memory pipe for in-process wiring / tests

protocol/                  -- low-level wire protocol (independently reusable)
  greet.go                 -- Greeting type, ParseGreeting, Negotiate
  handshake.go             -- the text and binary handshake primitives
  module-list.go           -- reading a "#list" answer
  args.go                  -- argument transmission, compat flags
  constants.go             -- protocol versions, flags, and other wire constants
  flist.go                 -- file list entries
  flist-reader.go          -- reading file lists
  flist-hardlink.go        -- abbreviated hard link entries
  flist-writer.go          -- writing file lists
  selector.go              -- transfer requests
  wireint.go               -- Varint, Varlong, LongInt, compressed NDX
  vstring.go               -- vstring encoding (length-prefixed strings)
  auth.go                  -- challenges and response hashes
  checksum.go              -- checksum1 (rolling), checksum2 (strong), SumHead
  md4-legacy.go            -- the MD4 of protocols below 27
  delta.go                 -- delta stream parsing and generation

protocol/mux/              -- multiplexed I/O framing (standalone library)
  mux.go                   -- Reader, Writer, message codes

contrib/fuse/              -- a module of its own: mounts any fs.FS (a Client, mainly) read-only through FUSE, with an rsyncfs command
```

The `protocol/` package implements every low-level wire format detail so that the root `rsyncfs/` package is just protocol orchestration plus `io/fs.FS` mapping.  The `protocol/` and `protocol/mux/` packages are usable independently by other rsync-shaped tools (batch-mode sync, rsync-over-custom-transport, protocol analysis, etc).

## `protocol/mux` -- multiplexed I/O framing

Standalone library with no dependency on anything else in rsyncfs.  It implements the MSG_DATA framing layer with transparent buffered I/O matching upstream's iobuf model.

### Constants

```go
// Message codes matching upstream rsync enum msgcode.
const (
    MsgData        uint8 = 0   // raw protocol data
    MsgErrorXfer   uint8 = 1   // transfer error message
    MsgInfo        uint8 = 2   // informational log message
    MsgError       uint8 = 3   // protocol-30 error
    MsgWarning     uint8 = 4   // protocol-30 warning
    MsgErrorSocket uint8 = 5   // socket error
    MsgLog         uint8 = 6   // log-only message
    MsgClient      uint8 = 7   // client log (never transmitted)
    MsgErrorUTF8   uint8 = 8   // UTF-8 conversion error
    MsgRedo        uint8 = 9   // reprocess flist index; payload: int32 LE ndx
    MsgStats       uint8 = 10  // transfer stats; payload: int64 total_read
    MsgBlockStats  uint8 = 11  // 4 KiB blocks touched; payload: int64 (proto >= 33)
    MsgIOError     uint8 = 22  // I/O error bitmask; payload: int32
    MsgIOTimeout   uint8 = 33  // timeout value; payload: int32 seconds
    MsgNoop        uint8 = 42  // keep-alive (proto 30 only); zero-length
    MsgErrorExit   uint8 = 86  // error exit signal; payload: 0 or int32
    MsgSuccess     uint8 = 100 // transfer complete; payload: int32 LE ndx
    MsgDeleted     uint8 = 101 // file deleted; payload: filename text
    MsgNoSend      uint8 = 102 // failed to open file; payload: int32 LE ndx
)

// MaxControlPayload is one more than the longest payload which a Reader takes from a control message (anything but MSG_DATA): upstream reads each into a buffer of BIGPATHBUFLEN bytes and ends the connection for one which does not fit.
// A Writer puts no such limit on what it sends, so a sender which means to keep a real peer from aborting has to keep to it itself.
const MaxControlPayload = 4096 + 1024
```

### Writer

Accumulates raw bytes via `Write()` and sends them as MSG_DATA frames on `Flush()`.  Control messages use `SendMsg()`, which flushes pending data first.

The buffer is bounded by a configurable size (default 32KB matching upstream's IO_BUFFER_SIZE).  When `Write()` would exceed this limit, the buffer is flushed automatically before more data is written.  This prevents unbounded memory growth during large file transfers and ensures the remote end receives data incrementally.

```go
// Writer wraps an io.Writer with multiplexed frame encoding.
// Normal data flows through Write() and is batched into MSG_DATA frames.
// Control messages use SendMsg().
type Writer struct{}

// NewWriter returns a Writer which frames what it is given for w.  A failure to write to w is final: a frame which went out in part leaves the stream with no place for another to start, so every call after it returns the same error.
func NewWriter(w io.Writer) *Writer

// Write accumulates raw bytes for batching into MSG_DATA frames.
// Matches upstream write_buf() -- caller never sees mux headers.
// If the buffer is full, it is flushed before more data is written, keeping buffered memory bounded by the configured buffer size.
func (w *Writer) Write(p []byte) (n int, err error)

// Flush sends accumulated data as MSG_DATA frame(s).
// No-op if buffer is empty.
func (w *Writer) Flush() error

// SendMsg sends a non-DATA message.  Flushes pending buffered data first to ensure MSG_DATA frames precede control messages.
func (w *Writer) SendMsg(code uint8, payload []byte) error

// SetBufferSize sets the maximum buffer size before auto-flush.
// A value of 0 disables auto-flush (buffer grows unbounded).
// The default is 32KB, matching upstream's IO_BUFFER_SIZE.
func (w *Writer) SetBufferSize(size int)
```

### Reader

Transparently unwraps MSG_DATA frames via `Read()`.  Control frames a peer may send at any moment are absorbed the way upstream absorbs them: log-level frames go to the Reader's `LogSink`, `MSG_ERROR_XFER` frames are accumulated (bounded) and attached to the error when the stream fails, `MSG_IO_ERROR` bits are collected, and `MSG_NOOP` and `MSG_IO_TIMEOUT` are ignored (deadlines are the transport owner's business).  A control message of `MaxControlPayload` bytes or more is a protocol error, refused before any of it is read, as upstream ends the connection for one.

```go
// Reader reads multiplexed frames from an io.Reader.
// Normal data flows through Read(), which transparently fetches MSG_DATA frames.
// Control messages use RecvMsg().
type Reader struct {
    // LogSink, if set, receives every log-level control frame the peer emits
    // (MsgInfo, MsgError, MsgWarning, the sibling log codes) as raw text.
    // MsgErrorXfer frames are not delivered here (accumulated for error
    // annotation instead); MsgNoop frames are ignored.  The text is the raw
    // wire payload (typically already newline-terminated), so log it with
    // `log.Print` or `fmt.Fprint` rather than a `*ln` variant.
    LogSink func(code uint8, text string)
}

func NewReader(r io.Reader) *Reader

// Read from the transparent buffer.  Fetches more MSG_DATA frames as needed.
// MsgErrorExit fails the read with ErrPeerExit.  Any other message the stream cannot absorb by itself (such as MsgNoSend) is consumed and returned as an *UnexpectedMsgError, after which reading may continue.  A failure which follows accumulated MSG_ERROR_XFER frames is a *XferError.
func (r *Reader) Read(p []byte) (n int, err error)

// RecvMsg reads a non-DATA message, skipping any pending MSG_DATA data.
func (r *Reader) RecvMsg() (code uint8, payload []byte, err error)

// ReadDataChunk reads the next MSG_DATA frame payload as a single chunk, treating interleaved control frames as Read() does.  Useful for bounded reads where the caller needs the frame boundary.
func (r *Reader) ReadDataChunk() ([]byte, error)

// IOError returns the union of the I/O error bits the peer has reported in MSG_IO_ERROR frames so far, as sent (mask with protocol.IOERRValidMask).
func (r *Reader) IOError() uint32

// UnexpectedMsgError carries a control message the data stream could not absorb.
type UnexpectedMsgError struct {
    Code    uint8
    Payload []byte
}

func (e *UnexpectedMsgError) Error() string

// XferError is returned by Read and ReadDataChunk when the stream fails after the peer emitted one or more MSG_ERROR_XFER frames.  It carries the peer's transfer-error messages so a bare EOF / truncated-stream error names the daemon's actual diagnostic instead of "unexpected EOF".  Unwrap() returns the underlying read error; the composed message trims each line's wire terminator while Diagnostics() returns the raw payloads.
type XferError struct {
    Err   error
    Diags []string
}

func (e *XferError) Error() string
func (e *XferError) Unwrap() error
// Diagnostics returns the peer's MSG_ERROR_XFER payloads, in order (raw).
func (e *XferError) Diagnostics() []string

// XferDiagnostics returns the peer's MSG_ERROR_XFER payloads accumulated so far, in order (nil if none), so a caller can annotate a non-read failure (like a checksum mismatch) with the daemon's actual diagnostic.
func (r *Reader) XferDiagnostics() []string

// WithXferDiags wraps err with the accumulated MSG_ERROR_XFER diagnostics (passing err through unchanged when none have accumulated).
func (r *Reader) WithXferDiags(err error) error

// ErrPayloadTooLarge is returned by Writer when a single SendMsg payload would not fit in the header's 24-bit length field (max ~16MB per frame), and is wrapped by the error of a Reader which meets a control message of MaxControlPayload bytes or more ("multiplexing overflow"), which it refuses before reading any of it.
// Neither end allocates what a frame header claims: a long payload is read in steps, so what is held follows what has arrived.
var ErrPayloadTooLarge error

// ErrPeerExit is the error of a Reader which reaches the peer's MSG_ERROR_EXIT, its word that it is ending the conversation.
var ErrPeerExit error
```

## `protocol` -- low-level wire protocol

The `protocol` package implements every wire encoding format and checksum algorithm.  It has no knowledge of `io/fs.FS` or high-level protocol flow, so it is usable by any rsync implementation.

### Greeting exchange

```go
// Greeting represents the rsync daemon greeting line.
type Greeting struct {
    Version     int      // protocol version (20-40)
    SubProtocol byte     // 0 = final release, nonzero = pre-release
    Digests     []string // supported auth digests in preference order
}

func ParseGreeting(line string) (*Greeting, error)
func (g *Greeting) String() string // "@RSYNCD: V.S d1 d2\n"

// ApplyDefaults fills zero-value fields: Version -> CurrentProtocolVersion, SubProtocol -> 0, Digests -> SupportedAuthDigests().  Idempotent.
func (g *Greeting) ApplyDefaults()

// Negotiate picks the best common version and digest between two greetings.
// Client's greeting must be first argument (digest negotiation follows client preference).  A side which sent no digest list gets the historical default: "md5" from proto 30 on, DigestLegacyMD4 below.  Two lists with nothing in common negotiate "", which only matters if authentication is then required.
func Negotiate(client, server Greeting) (version int, subProtocol byte, digest string, err error)
```

### Authentication

Challenges are text: the response hashes them exactly as they appear on the wire.

```go
// DigestLegacyMD4 is the auth digest negotiated below proto 30 when one side sent no digest list: MD4 fed four zero bytes ahead of the data.  It is never listed in a greeting.
const DigestLegacyMD4 = "md4-legacy"

// SupportedAuthDigests returns the digests a daemon greeting offers for authentication, strongest first (upstream valid_auth_checksums).  Each end chooses from its peer's list by the order of its own, so lists have to agree on that order.
func SupportedAuthDigests() []string

// NewAuthChallenge returns a fresh random challenge in its wire form.
func NewAuthChallenge() (string, error)

// AuthHash computes digest(password + challenge) for any of SupportedAuthDigests, or DigestLegacyMD4.
func AuthHash(digest, password, challenge string) ([]byte, error)
```

### Wire encodings

All multi-byte integers are little-endian on the wire.

```go
// --- Fixed-width integers ---

func WriteInt32(w io.Writer, v int32) error   // 4 bytes LE
func ReadInt32(r io.Reader) (int32, error)    // 4 bytes LE
func WriteUint16(w io.Writer, v uint16) error // 2 bytes LE (shortint)
func ReadUint16(r io.Reader) (uint16, error)  // 2 bytes LE (shortint)
func WriteUint32(w io.Writer, v uint32) error // 4 bytes LE (mtime on proto < 30 file lists)
func ReadUint32(r io.Reader) (uint32, error)  // 4 bytes LE

// --- Variable-length integers (protocol >= 30) ---

func WriteVarint(w io.Writer, v int32) error
func ReadVarint(r io.Reader) (int32, error)
func WriteVarlong(w io.Writer, v int64, minBytes byte) error
func ReadVarlong(r io.Reader, minBytes byte) (int64, error)

// --- Legacy longint (protocol < 30) ---

func WriteLongInt(w io.Writer, v int64) error
func ReadLongInt(r io.Reader) (int64, error)

// --- vstring (length-prefixed string) ---

func WriteVstring(w io.Writer, s string) error
func ReadVstring(r io.Reader) (string, error)

// --- Compressed NDX (protocol >= 30) ---

// NdxState tracks delta-encoding state for compressed NDX, for one direction of one connection.  The zero value is ready for use.
type NdxState struct{}

// WriteNdx writes a compressed NDX.  NDX_DONE (-1) is a single byte 0x00.
func (s *NdxState) WriteNdx(w io.Writer, ndx int32) error

// ReadNdx reads a compressed NDX.  Returns -1 for NDX_DONE.
func (s *NdxState) ReadNdx(r io.Reader) (int32, error)
```

### Protocol version constants

```go
const (
    MinProtocolVersion  = 20 // oldest supported
    OldProtocolVersion  = 25 // threshold for "very old" warning
    CurrentProtocolVersion = 33 // latest
    MaxProtocolVersion  = 40 // forward-compatibility headroom
)
```

### Compat flag constants

```go
const (
    CompatIncRecurse        = 1 << 0 // 'i' -- incremental file list
    CompatSymlinkTimes      = 1 << 1 // 'L' -- receiver can set symlink times
    CompatSymlinkIconv      = 1 << 2 // 's' -- sender converts symlink content
    CompatSafeFlist         = 1 << 3 // 'f' -- safe incremental file list
    CompatAvoidXattrOptim   = 1 << 4 // 'x' -- avoid xattr optimization
    CompatChksumSeedFix     = 1 << 5 // 'C' -- proper seed order (seed + data)
    CompatInplacePartialDir = 1 << 6 // 'I' -- inplace partial dir
    CompatVarintFlistFlags  = 1 << 7 // 'v' -- varint xmit flags
    CompatId0Names          = 1 << 8 // 'u' -- send id0 names
)
```

### IO error constants

Bitmask values carried in `MSG_IO_ERROR`.  Peer-supplied values must be masked with `IOERRValidMask` before use (rsync 3.5.0+).

```go
const (
    IOERRGeneral   = 1 << 0 // general I/O error
    IOERRVanished  = 1 << 1 // file vanished during transfer
    IOERRDelLimit  = 1 << 2 // delete limit reached

    // Mask of all defined IOERR_* bits.  Sanitize peer-supplied
    // MSG_IO_ERROR payloads against this to prevent a malicious peer
    // from setting arbitrary undefined bits in the local io_error.
    IOERRValidMask = IOERRGeneral | IOERRVanished | IOERRDelLimit
)
```

### Xmit flag constants

```go
const (
    XmitTopDir           = 1 << 0
    XmitSameMode         = 1 << 1
    XmitSameRdevPre28    = 1 << 2 // proto < 28 devices and specials
    XmitExtendedFlags    = 1 << 2 // proto >= 28 (replaces XmitSameRdevPre28)
    XmitNoContentDir     = 1 << 8 // proto 30+ dirs (alias of XmitSameRdevMajor's bit)
    XmitSameUID          = 1 << 3
    XmitSameGID          = 1 << 4
    XmitSameName         = 1 << 5
    XmitLongName         = 1 << 6
    XmitSameTime         = 1 << 7
    XmitSameRdevMajor    = 1 << 8  // proto 28+ devices / proto 30+ dirs (NoContentDir)
    XmitHlinked          = 1 << 9
    XmitSameDevPre30     = 1 << 10 // proto 28-29
    XmitUserNameFollows  = 1 << 10 // proto 30+
    XmitRdevMinor8Pre30  = 1 << 11 // proto 28-29
    XmitGroupNameFollows = 1 << 11 // proto 30+
    XmitHlinkFirst       = 1 << 12 // proto 30+
    XmitIoErrorEndlist   = 1 << 12 // proto 31+ with extended flags
    XmitModNsec          = 1 << 13 // proto 31+
    XmitSameAtime        = 1 << 14
    XmitCrtimeEqMtime    = 1 << 17
)
```

### Item flag constants

```go
const (
    ItemReportAtime         = 1 << 0
    ItemReportChange        = 1 << 1
    ItemReportSize          = 1 << 2  // regular files / time-fail for symlinks
    ItemReportTime          = 1 << 3
    ItemReportPerms         = 1 << 4
    ItemReportOwner         = 1 << 5
    ItemReportGroup         = 1 << 6
    ItemReportACL           = 1 << 7
    ItemReportXattr         = 1 << 8
    ItemReportCrtime        = 1 << 10
    ItemBasisTypeFollows    = 1 << 11
    ItemXnameFollows        = 1 << 12
    ItemIsNew               = 1 << 13
    ItemLocalChange         = 1 << 14
    ItemTransfer            = 1 << 15 // request file data transfer
    ItemMissingData         = 1 << 16 // client has no local copy
    ItemDeleted             = 1 << 17
    ItemMatched             = 1 << 18
)
```

### Special NDX values

```go
const (
    NdxDone     int32 = -1 // all file lists complete
    NdxFlistEOF int32 = -2 // end of sub-list (inc_recurse)
)
```

### Checksum algorithms

```go
// SumHead is the checksum header sent before block checksums.
// All fields are int32 LE on the wire.
type SumHead struct {
    Count     int32 // block count (0 = empty file)
    BLength   int32 // block size
    S2Length  int32 // strong hash length (only if proto >= 27)
    Remainder int32 // final partial block size
}

func WriteSumHead(w io.Writer, sh SumHead, version int) error
func ReadSumHead(r io.Reader, version int) (SumHead, error) // rejects out-of-range values (upstream read_sum_head guards)

// MaxStrongHashLength bounds a peer-supplied s2length.  Upstream accepts up to the length of the negotiated digest, but its generator never asks for more than this (upstream SUM_LENGTH).
const MaxStrongHashLength = 16

// Checksum1 computes the rsync rolling checksum (Adler-32-inspired) over *signed* bytes, with s1 in the low 16 bits and s2 in the high 16 bits.
func Checksum1(data []byte) uint32

// Checksum2 computes the strong block hash with seed, truncated to s2Length.
// The seed is only mixed in when non-zero.  MD4 appends it, and below proto 27 is upstream's legacy MD4 variant.  MD5 prepends it when seedFix (CF_CHKSUM_SEED_FIX) is set and appends it otherwise.  SHA-1 prepends it.
func Checksum2(data []byte, digest string, version, s2Length int, seed int32, seedFix bool) []byte

// NewFileHash returns the whole-file transfer checksum the sender appends after each delta, in streaming form.  Below proto 30 it is MD4(seed + data) (the legacy variant below proto 27); from proto 30 on it is the unseeded digest of the data.
func NewFileHash(digest string, version int, seed int32) (hash.Hash, error)

// FileChecksum is the NewFileHash digest of data, or nil for an unsupported digest.
func FileChecksum(data []byte, digest string, version int, seed int32) []byte

// SupportedChecksums returns the transfer checksums offered in negotiation, in upstream's order of preference.
func SupportedChecksums() []string
```

### Delta stream

Two APIs: streaming (hot path during transfer) and batch (testing, batch-mode tools).  The batch functions are implemented on top of the streaming ones.

```go
// --- Single-token streaming ---

// DeltaWriter sends delta tokens one at a time.
// The generator uses this during hash_search() to emit tokens as they are discovered, avoiding buffering the entire stream.
type DeltaWriter struct{}

func NewDeltaWriter(w io.Writer) *DeltaWriter

// WriteLiteral sends a literal data token (new bytes the sender doesn't have).
func (w *DeltaWriter) WriteLiteral(data []byte) error

// WriteMatch sends a match token ("reuse block N from the basis file").
func (w *DeltaWriter) WriteMatch(blockIdx int32) error

// WriteEnd sends the end-of-stream marker.
func (w *DeltaWriter) WriteEnd() error

// DeltaReader consumes delta tokens one at a time.
// The receiver uses this to reconstruct the file without buffering the full token list.
type DeltaReader struct{}

func NewDeltaReader(r io.Reader) *DeltaReader

// ReadToken returns the next token.  If data is non-nil it's a literal, only valid until the next call (len(data) > 0); if data is nil and blockIdx >= 0 it's a match reference; if isEnd is true the stream is complete.
func (r *DeltaReader) ReadToken() (data []byte, blockIdx int32, isEnd bool, err error)

// --- Batch API (convenience) ---

// DeltaToken represents a single command in the delta stream.
type DeltaToken struct {
    Literal []byte      // non-nil for literal data
    BlockIdx int32      // valid when Literal is nil (token reference)
}

// ParseDeltaStream reads all delta tokens from r until the end marker.
// Convenience wrapper around DeltaReader -- loads full stream into memory.
func ParseDeltaStream(r io.Reader) ([]DeltaToken, error)

// WriteDeltaStream writes delta tokens to w.
// Convenience wrapper around DeltaWriter.
func WriteDeltaStream(w io.Writer, tokens []DeltaToken) error
```

### File list wire format

```go
// MaxPathLen is the longest filename the parser will accept (upstream MAXPATHLEN); a peer-supplied name length past it is an overflow error.
const MaxPathLen = 4096

// FlistEntry is a parsed file list entry.
type FlistEntry struct {
    Name       string
    Mode       uint32  // raw wire mode (S_IFDIR | 0755, etc)
    Size       int64
    Mtime      int64   // seconds
    ModNsec    int32   // nanoseconds (proto >= 31, 0 if not present)
    Atime      int64   // seconds (only if atimes enabled)
    UID        int32
    GID        int32
    UserName   string  // only if XmitUserNameFollows
    GroupName  string  // only if XmitGroupNameFollows
    RdevMajor  uint32  // for devices
    RdevMinor  uint32  // for devices
    LinkTarget string  // for symlinks
    Hlinked    bool    // proto >= 30, as read: a member of a hard link group
    HlinkNdx   int32   // proto >= 30, as read: the index of the group's first entry in the list

    Nlink      int64   // link count: a writer takes more than one to mean hard links
    Dev        int64   // hard link device (on the wire, as-is, below proto 30)
    Ino        int64   // hard link inode
    // Checksum for always_checksum files
    Checksum []byte
    TopDir       bool // the transfer's root directory (XMIT_TOP_DIR)
    NoContentDir bool // proto >= 30: contents are not in this list (XMIT_NO_CONTENT_DIR)
}

// FlistReader reads file list entries from a byte stream.
type FlistReader struct{}

func NewFlistReader(r io.Reader, version int, varintFlistFlags bool) *FlistReader
func (r *FlistReader) ReadEntry() (*FlistEntry, error) // io.EOF only after the end-of-list marker; truncation wraps io.ErrUnexpectedEOF
func (r *FlistReader) IOError() int                    // IOERR* bits from the end-of-list marker

// The Set* methods mirror the preserve/feature flags the sender saw in the client args; they must be set before ReadEntry so the reader knows which conditional fields to expect.
func (r *FlistReader) SetAtimes(enabled bool)
func (r *FlistReader) SetPreserveUID(enabled bool)
func (r *FlistReader) SetPreserveGID(enabled bool)
func (r *FlistReader) SetPreserveDevices(enabled bool)
func (r *FlistReader) SetPreserveSpecials(enabled bool) // rdev fields of FIFOs and sockets, proto < 31
func (r *FlistReader) SetPreserveLinks(enabled bool)
func (r *FlistReader) SetPreserveHardlinks(enabled bool)
func (r *FlistReader) SetAlwaysChecksum(enabled bool)
func (r *FlistReader) SetChecksumDigest(digest string) // of those checksums, if not md4 or md5
func (r *FlistReader) SetIncRecurse(enabled bool) // number the list from 1, as the first of an incremental recursion

// FlistWriter writes file list entries to a writer.
type FlistWriter struct{}

func NewFlistWriter(w io.Writer, version int, varintFlistFlags bool) *FlistWriter
func (w *FlistWriter) WriteEntry(e *FlistEntry) error // tells which entries are hard links from their Nlink, Dev, and Ino
func (w *FlistWriter) SetAtimes(enabled bool)
func (w *FlistWriter) SetPreserveUID(enabled bool)
func (w *FlistWriter) SetPreserveGID(enabled bool)
func (w *FlistWriter) SetPreserveDevices(enabled bool)
func (w *FlistWriter) SetPreserveSpecials(enabled bool) // rdev fields of FIFOs and sockets, proto < 31
func (w *FlistWriter) SetSafeFlist(enabled bool)        // CF_SAFE_FLIST negotiated
func (w *FlistWriter) SetPreserveLinks(enabled bool)
func (w *FlistWriter) SetPreserveHardlinks(enabled bool)
func (w *FlistWriter) SetAlwaysChecksum(enabled bool)
func (w *FlistWriter) SetChecksumDigest(digest string) // of those checksums, if not md4 or md5
func (w *FlistWriter) SetID0Names(enabled bool)
func (w *FlistWriter) WriteIDLists() error          // uid list then gid list, after the end marker
func (w *FlistWriter) WriteIOErrorTrailer(ioError int) error
func (w *FlistWriter) WriteEndMarker(ioError int) error // carries io_error where the protocol's marker can
```

### Selector wire format

```go
// Selector is a file transfer request sent by the generator.
type Selector struct {
    Ndx   int32  // file list index (NDX_DONE = -1)
    Iflags int   // item flags (proto >= 29; for older, defaults to ItemTransfer|ItemMissingData)
    // Optional fields (only present when corresponding iflags bits are set):
    BasisType byte    // if ItemBasisTypeFollows
    Xname     string  // if ItemXnameFollows
}

// ReadSelector reads a selector from r.
// For proto < 30, Ndx is read as int32 LE.  For proto >= 30, compressed NDX.
// For proto < 29, iflags defaults to ItemTransfer | ItemMissingData.
func ReadSelector(r io.Reader, ndx *NdxState, version int) (*Selector, error)

// WriteSelector writes a selector to w.
// For proto < 30, Ndx is written as int32 LE.  For proto >= 30, compressed NDX.
// For proto < 29, iflags is not written.
func WriteSelector(w io.Writer, ndx *NdxState, version int, sel *Selector) error
```

### Argument transmission

```go
// ReadArgs reads null-terminated (proto >= 30) or newline-terminated (proto < 30) rsync command-line arguments.  Terminated by double delimiter.  Both the number and length of arguments are bounded.
func ReadArgs(r io.Reader, version int) ([]string, error)

// WriteArgs writes arguments in the appropriate format for the protocol version.
func WriteArgs(w io.Writer, args []string, version int) error

// ResolveCompatFlags builds the server's compat flags based on its capabilities and the client's advertised feature flags from clientInfo.
func ResolveCompatFlags(serverCaps int, clientInfo string) int
```

Interpreting the arguments is the server's policy, and lives in the root package.

### Handshake primitives

These are building blocks for the full handshake.  The root `rsyncfs/` package composes them.

```go
// ReadGreeting reads a greeting line from r.
func ReadGreeting(r io.Reader) (*Greeting, error)

// WriteGreeting writes a greeting line to w.
func WriteGreeting(w io.Writer, g Greeting) error

// ReadModuleRequest reads the module name (#list or actual module).
func ReadModuleRequest(r io.Reader) (string, error)

// WriteModuleRequest writes the module name (#list or actual module) as a newline-terminated line.
func WriteModuleRequest(w io.Writer, moduleName string) error

// WriteModuleList writes the tab-separated module listing (%-15s\t%s per module).  The @RSYNCD: EXIT terminator follows for proto >= 25 only; below 25 the connection close is the terminator.
func WriteModuleList(w io.Writer, modules []ModuleInfo, version int) error

// ReadModuleList reads the daemon's answer to "#list", skipping lines which are not tab-separated (a message of the day).
func ReadModuleList(r io.Reader, version int) ([]ModuleInfo, error)

type ModuleInfo struct {
    Name    string
    Comment string
}

// ReadAuthChallenge reads lines up to the daemon's answer to a module request, returning the challenge text, or "" for @RSYNCD: OK.
func ReadAuthChallenge(r io.Reader) (string, error)

// WriteAuthChallenge writes an AUTHREQD line carrying challenge verbatim.
func WriteAuthChallenge(w io.Writer, challenge string) error

// WriteAuthOK writes the @RSYNCD: OK response.
func WriteAuthOK(w io.Writer) error

// ReadAuthResponse reads the username and digest (unpadded base64 on the wire) from the client.
func ReadAuthResponse(r io.Reader) (username string, digest []byte, err error)

// WriteAuthResponse writes the username and digest to the server.
func WriteAuthResponse(w io.Writer, username string, digest []byte) error

// ReadCompatFlags reads the compat flags varint from the server (proto >= 30).
// Returns 0 for proto < 30.
func ReadCompatFlags(r io.Reader, version int) (int, error)

// WriteCompatFlags writes the compat flags varint to the client (proto >= 30).
// No-op for proto < 30.
func WriteCompatFlags(w io.Writer, flags int, version int) error

// Algorithms holds the negotiated result for both algorithm categories.
type Algorithms struct {
    Checksum string // e.g. "md5"
    Compress string // e.g. "zlib" (empty if compression not negotiated)
}

// DefaultAlgorithms returns the default algorithms for the given protocol version without any wire exchange.  Checksum is "md5" (proto >= 30) or "md4" (proto < 30); compression is always "zlib".  No data is sent or received.
// Use this when CF_VARINT_FLIST_FLAGS is not set.
//
// Use together with NegotiateAlgorithms to handle both negotiated and non-negotiated paths:
//
//	var algos protocol.Algorithms
//	if compatFlags&protocol.CompatVarintFlistFlags != 0 {
//	    algos, err = protocol.NegotiateAlgorithms(rw, myChecksums, myCompressions)
//	} else {
//	    algos = protocol.DefaultAlgorithms(version)
//	}
func DefaultAlgorithms(version int) Algorithms

// NegotiateAlgorithms performs the full vstring exchange for both checksums and compression in a single call.  Both sides send their lists before reading the peer's lists to avoid deadlock.  Each side picks its own most-preferred algorithm that also appears in the peer's list (not the client's first acceptable choice).  When both sides emit their list in table (strongest-first) order, they converge on the strongest mutual choice; a peer that front-loads a weaker name only desyncs itself.
//
// Either list may be nil, for a side which was told its algorithm and so exchanges nothing for it.  myCompressions is only used when compression is enabled.
//
// This function is only called when CF_VARINT_FLIST_FLAGS is set.  When the flag is not set, use DefaultAlgorithms instead (no wire data exchanged).
func NegotiateAlgorithms(rw io.ReadWriter, myChecksums []string, myCompressions []string) (Algorithms, error)

// ReadChecksumSeed reads the 4-byte LE checksum seed.
func ReadChecksumSeed(r io.Reader) (int32, error)

// WriteChecksumSeed writes the 4-byte LE checksum seed.
func WriteChecksumSeed(w io.Writer, seed int32) error

// ParseError checks if line is an @ERROR: response.  Returns nil if not an error line, or an error with the message text otherwise.
// Callers invoke preemptively at any protocol point where an error is possible.
//
// Usage:
//
//	line, _ := readline(r)
//	if err := ParseError(line); err != nil {
//	    return nil, err
//	}
//	// handle success path
func ParseError(line string) error {
    msg, ok := strings.CutPrefix(line, "@ERROR: ")
    if !ok {
        return nil
    }
    return errors.New(msg)
}

// WriteError writes an @ERROR: line.
func WriteError(w io.Writer, msg string) error
```

### Binary version exchange (SSH/rsh transport)

```go
// ExchangeVersion performs the binary version exchange used by SSH/rsh transport.
// Sends our version, reads remote version, returns negotiated version.
func ExchangeVersion(rw io.ReadWriter, ourVersion int) (int, error)
```

## `rsyncfs` -- root package (Client / Server)

The main API of the library.  It builds on `protocol/` for all wire details and presents `io/fs.FS` interfaces for filesystem-shaped access.

### Server

```go
// Server represents an rsync daemon that serves one or more modules.
// Construct with NewServer.  A single Server handles multiple connections.
type Server struct {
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
    // than a `*ln` variant.
    LogSink func(code uint8, text string)

    // MaxBlockLength is the longest block length which a client may ask the
    // Server to match its files against.  Protocols from 30 on do not allow
    // more than 128KB, but older ones allow 512MB, and a transfer takes
    // memory of about three times the length (never more than the file).  A
    // request for a longer block is refused by name.  Zero, or less, means
    // DefaultMaxBlockLength.
    MaxBlockLength int
}

// DefaultMaxBlockLength is 16MB: far past what a client picks for itself (the
// square root of the file's size, so less than this for any file below
// 256TB), and past what any protocol from 30 on can say.
const DefaultMaxBlockLength = 1 << 24

// NewServer lists modules to clients in the order given.  A module needs a filesystem and a unique name which is a single path element, and its comment, a line of the listing, can hold no line break or NUL.  A nil module is an error.
func NewServer(mods ...*ServerModule) (*Server, error)

// ServerModule wraps a backing filesystem with rsync module configuration.
type ServerModule struct {
    Name    string // module name
    Comment string // displayed in #list; no line break or NUL

    // FS is the filesystem served.  Paths chosen by clients are confined to it, including through its symbolic links, but an implementation such as os.DirFS does not defend against a link being swapped in while a request is running; prefer the filesystem of an os.Root, though until Go opens the directories above a name for searching alone (https://go.dev/issue/81605) it cannot serve names below a directory which the server can search but not read.
    //
    // A file is sent as it is read, as far as the size its Stat reported when it was opened.
    FS fs.FS

    // ReadOnly records that pushes are to be refused as such.  Writing is not
    // supported yet, so they are refused either way.
    ReadOnly bool

    // AuthCallback authenticates a user for this module (matching rsync's
    // per-module secrets file model).  It returns the raw response expected
    // from username for the given challenge under the named digest, or an
    // error to reject; PasswordAuth computes the expected response from a
    // password.  Nil means no authentication is required for this module.
    // The callback may reject a digest it finds too weak, as upstream's
    // "auth digest" setting does.
    AuthCallback func(username, digest, challenge string) ([]byte, error)
}

// HandleConnection runs the full rsync daemon protocol on a single connection.
// The rw is the underlying transport (TCP socket, pipe, etc).
// Returns when the connection is complete or an error occurs.  A request for something unsupported is refused with a message naming it, and that refusal is also returned.
// A conversation which fails after the handshake ends as upstream's does: from protocol 31 (outside the final goodbye) the client is told the exit status, and the call does not return until the client has answered or hung up, so that closing rw does not reset a connection with the client's last requests unread.  Where a client does neither, a deadline which the caller sets on rw ends the wait.  Any other failure returns after a delay of 100 ms, which gives a client the time to finish with its own status before the connection is closed under it.
func (s *Server) HandleConnection(rw io.ReadWriter) error
```

**What a client may ask for.**  The client's arguments decide which fields and phases exist on the wire, so the server works from an allowlist: anything it does not understand is refused by name rather than ignored.

- paths: files, directories (with or without a trailing slash), several sources, wildcards, escaped and protected (`-s`) arguments; a missing path is reported and the rest are served
- wildcards are read as a daemon reads them, by rsync's own `wildmatch` (and not `path.Match`, which a client could tell from it): `[!x]` and `[^x]` both negate a class, a class can name a POSIX one such as `[[:alpha:]]`, `*` and `?` stop at a `/` which `**` crosses, and a pattern which is malformed matches nothing
- listing: `-r`, `-d`, neither, and `--list-only`
- metadata: `-l`, `-o`, `-g`, `-D`, `--specials`, `-H` (hard links are known where a module's `fs.FS` gives device and inode numbers, as a `*syscall.Stat_t` from `FileInfo.Sys` on Unix does), `--numeric-ids`
- transfer: `-n`, `--inplace`, `--checksum-seed`, `--ignore-missing-args`, `--ignore-errors`, and delete statistics
- options which only affect the client's own side, output, or pacing (`--delete` and friends, `--partial`, `--timeout`, `--bwlimit`, etc)
- a module name which is preceded by `#early_input=<len>` and that many bytes, as `--early-input` sends them: the bytes are read and dropped, as a daemon with no `early exec` does, and a length which is not from 1 to 5120 is refused
- refused: pushes, compression (`-z`), `-c`, `--checksum-choice`, filter rules (other than the `- /*/*` with which old clients list a single level), `-R`, `-L`, `-x`, `-A`, `-X`, atimes and crtimes, `--append`, `--files-from`, and anything else not listed above

Only regular files, directories, and symbolic links are served; other files are skipped with a message.  A file or directory which cannot be read is reported to the client, which sees the same I/O error bits an upstream daemon would send, and the transfer carries on.  A file which was listed and is gone by the time it is wanted is only a warning (a message in the log, and `IOERR_VANISHED`), as for upstream, so that a client exits with status 24 from protocol 30 on and not the 23 of an error; a client below 30 is sent it as a plain message (as upstream's daemon does for 28 and 29), and below 28 as an error.  A file which is gone along with the directory it was listed under (the directory part of the argument which named it) is not a vanished one, though, but a failure to go into that directory (`change_dir "dir" (in module) failed`, with `IOERR_GENERAL`, so the 23 of an error), as upstream's sender has it, and the transfer carries on with the sources which follow.  Everything the Server says to a client's log is cut to the length a real client reads (`mux.MaxControlPayload`, with "[...]" at the cut, as upstream does), since a name which the client chose can be thousands of bytes, and quoting it makes it longer.

Files are read as they are sent, so the memory a transfer takes grows with the client's block size rather than the file size: about three block lengths, and never more than the file.  Protocols below 30 allow blocks of 512MB, so how long a block a client may ask for is the caller's to say (`Server.MaxBlockLength`, 16MB unless set), and one which asks for more is refused by name.  The strong sums of its blocks (up to 16 million of them) are held too, and what they take follows what the client has sent.  A file which turns out to be unreadable, or shorter than it was, after its data has started is padded with zeros and sent with a checksum which cannot match, along with the reason.

**Design notes for Server:**

- The server implements the daemon socket protocol exclusively.  SSH/rsh transport uses a different protocol flow (no greeting, no module selection, no auth, no argument transmission, binary version exchange instead) and is not supported.  If SSH/rsh support is needed, it would require a separate API.
- `HandleConnection` is the single entry point -- one call per connection.  The Server itself is stateless and reusable.
- `Server.Greeting` and `ServerModule.AuthCallback` are direct fields, not passed per-call.  This prevents per-connection config mutation and keeps the API surface minimal -- there's no `HandleOptions` struct to wire up on every call.
- Auth is per-module (via `ServerModule.AuthCallback`), matching rsync's per-module secrets file model.
- Symbolic links among a requested path's directories (and a final one asked for with a trailing slash) are resolved by the server itself, refusing absolute targets and any which climb out of the module.
- The server's output is multiplexed on every supported protocol version (started in the handshake for proto < 23, in the transfer phase for proto 23 and up); its input (filter list, selectors) is multiplexed for proto >= 30 and raw below.  This I/O mode split is internal to `HandleConnection`.
- Peer logging control frames interleaved on the multiplexed input (the MSG_INFO group, see [protocol/mux]) are routed to `Server.LogSink` (or dropped when it is nil); `MSG_ERROR_XFER` frames are accumulated and attached to the transfer error instead, so a truncated stream names the peer's actual diagnostic.  Either way a mid-protocol log frame does not interrupt the data stream.

### Client

```go
// Client is an rsync daemon seen as a filesystem.  It is configuration only: every operation dials its own connection (the protocol is one batch session per connection), so a Client is safe for concurrent use.
type Client struct {
    // Module is the rsync module name.  Empty string enables root mode
    // (modules as top-level directories).
    Module string

    // Greeting is sent to the server during the greeting exchange.
    // Zero-value fields are filled by [protocol.Greeting.ApplyDefaults].
    Greeting protocol.Greeting

    // AuthUser is the username for module authentication.
    // Empty string means anonymous access.
    AuthUser string

    // AuthResponse computes the auth response hash given the negotiated
    // digest algorithm and the server's challenge (the text as sent).
    // Returns raw hash bytes (base64 encoding is handled by the library).
    // Nil means anonymous access.  Use PasswordAuth for standard flow.
    AuthResponse func(digest, challenge string) ([]byte, error)

    // LogSink, if set, receives every log-level control frame the daemon
    // emits except MSG_ERROR_XFER -- those are accumulated and attached to
    // the error of the operation instead.  It may be called concurrently when
    // the Client is used concurrently.
    LogSink func(code uint8, text string)

    // MaxListMemory is the memory which one file list may take: about 256
    // bytes an entry, and the length of each name and link target.  A list
    // which would take more is an error.  Zero, or less, means
    // DefaultMaxListMemory.
    MaxListMemory int64

    // Dial opens a connection to the daemon for one operation.  The module
    // argument is the target module, or "" for a module listing.  The Client
    // closes the connection when the operation is over.
    Dial func(module string) (io.ReadWriteCloser, error)
}

// DefaultMaxListMemory is 512MB, which holds over a million entries with names
// of ordinary length.
const DefaultMaxListMemory = 512 << 20

var (
    _ fs.FS         = (*Client)(nil)
    _ fs.ReadDirFS  = (*Client)(nil)
    _ fs.StatFS     = (*Client)(nil)
    _ fs.ReadLinkFS = (*Client)(nil)
)

// Open opens the named file or directory, following symbolic links.
func (c *Client) Open(name string) (fs.File, error)

// Stat describes the named entry, following symbolic links.
func (c *Client) Stat(name string) (fs.FileInfo, error)

// ReadDir lists the named directory, sorted by name.
func (c *Client) ReadDir(name string) ([]fs.DirEntry, error)

// Lstat describes the named entry without following a final symbolic link.
func (c *Client) Lstat(name string) (fs.FileInfo, error)

// ReadLink returns the target of the named symbolic link.
func (c *Client) ReadLink(name string) (string, error)

// PasswordAuth returns an AuthResponse function for the standard digest flow: digest(password + challenge).  A ServerModule.AuthCallback can use it to compute the response it expects.
func PasswordAuth(password string) func(digest, challenge string) ([]byte, error)

// ErrIncompleteList reports that the daemon hit I/O errors while building a file list.  ReadDir returns it along with the entries which were listed, and a name which cannot be found carries it in addition to fs.ErrNotExist.
var ErrIncompleteList error

// BufPipe returns two connected, in-memory io.ReadWriteCloser ends, each backed by a bounded 32KB buffer.  Unlike net.Pipe or io.Pipe (zero capacity: a write blocks until the peer reads), each direction buffers, so the rsync handshake -- which has both sides write before reading -- completes in-process.  Use for wiring Client to Server without a network.
func BufPipe() (a, b io.ReadWriteCloser)
```

**Each operation asks for only what it needs.**

| operation | asked of the daemon |
|-----------|---------------------|
| `Lstat`, `Stat` | the one entry, without recursion |
| `ReadDir` | one directory's contents, without recursion |
| `Open` of a directory | the one entry; the contents are listed on the first `ReadDir` |
| `Open` of a regular file | the one entry, then its data on the same connection |

**Design notes for Client:**

- `Client` is a plain config struct -- no constructor, no hidden state.  Zero-value fields get defaults lazily.
- `Dial` is the transport abstraction: the caller provides TCP dialing, SSH session creation, etc.  A caller with a single ready-made stream returns it from `Dial` once.
- Names are escaped so that the daemon never treats them as patterns, and an entry which was not asked for is a protocol error, as is any name which `fs.ValidPath` rejects.
- Releases of rsync before 3.0 (known by their bare greeting) can take a requested name beginning with "-" for options.  Such a name is asked for as the module root, recursively, behind filter rules keeping only it and the directories on the way, which the daemon never reads as options.  The daemon cannot then follow symbolic links among those directories, so the Client does.
- Symbolic links: the daemon resolves links among a name's directories; the Client follows a final one itself for `Open` and `Stat`, refusing absolute targets and any which leave the module, up to 40 deep.
- File data streams: `Read` pulls from the connection as the caller consumes it, with no buffering of whole files and no goroutines.  The protocol's checksum covers the whole file, so it can only be verified at the end: a mismatch is returned by `Read` in place of `io.EOF`, and data already read must then be discarded.  `Close` before the end just hangs up.  A file may be sent a little longer than it was listed (it can grow in between, and an appended log often does), but not by more than its size and a megabyte: past that `Read` fails, so that a daemon which does not stop cannot make `fs.ReadFile` take everything it is given.
- A daemon does not choose how much a `Client` keeps or how long it reads.  A file list may take 512MB unless `Client.MaxListMemory` says otherwise (about 256 bytes an entry and the length of each name), the lines of a message of the day or a module listing which are not modules are read up to 65536, a listing holds at most 4096 modules, what a daemon says between an empty file list and its hangup is read up to 64KB (it is let finish, since a release as old as 2.6.0 which cannot tell us of an I/O error ends with a stream error of its own in place of its status), and a daemon which asks for authentication more than three times gets no more answers, since each says what the password hashes to for a challenge it chose.  A transport which is slow rather than large is for the caller to give a deadline (in `Dial`).
- Every error from an `fs.FS` method is an `*fs.PathError`.
- `FileInfo.Sys()` returns the entry's `*protocol.FlistEntry`, which carries what `io/fs` has no room for (ownership, device numbers, hard links, etc).
- An entry of a type which `io/fs` has no word for (a Solaris door, an event port, or a whiteout, which a daemon on those systems can list) is listed as `fs.ModeIrregular`, and fails when it is read, as a device or a FIFO does.
- Hard links are asked for (`-H`) and reported as the daemon gives them, which depends on the protocol version in use.  From protocol 30, `Hlinked` says that the file has other names and `HlinkNdx` is only a position in the daemon's list, so it means nothing outside one listing.  Below 30 (for every regular file below 28, and for those with several links in 28 and 29) the entry holds the daemon's own `Dev` and `Ino`, which match across directories.  A single request cannot say more than that, since a daemon only groups hard links within one request.
- `io.ReaderAt` is intentionally **not** implemented: the protocol has no random access, and supporting it would mean caching, which belongs in the caller.

### Root mode: module comment representation

In root mode (`Module == ""`), modules are presented as top-level directories.  To preserve the module's "comment" metadata through the `fs.FS` interface (without type assertions or custom methods), each module emits **two** directory entries:

- `<module>` -- the canonical directory (the actual module, `Open` target)
- `.<module>\t<comment>` -- a **symlink** pointing to `<module>` (hidden by default, preserves `#list` tab-separated format, visible in `ls -la`, sorts predictably)

`Lstat` and `ReadLink` report the symlink as such and `Open` follows it, which keeps `ReadDir` → `Open` isomorphic.  A comment holding a "/" or NUL cannot be part of a name, so such a module gets no comment entry.  A listing line is taken for a module only if it is tab-separated with a usable name, since a daemon's message of the day arrives ahead of the listing in the same form.  A name under a module which does not exist is `fs.ErrNotExist`.

### Future: writability (push operations)

When bidirectional transfers are implemented, the Client gains push capability:

```go
// Send sends the source FS to the remote module.
// Each file in src is transferred to the server using the rsync push protocol.
// The connection comes from Client.Dial.
func (c *Client) Send(src fs.FS) error
```

And the Server gains a receive callback:

```go
type ServerModule struct {
    // ... existing fields ...

    // WriteFS is the backing filesystem for push operations.
    // If nil and ReadOnly is false, the module's FS must implement
    // a writable interface (TBD -- likely a separate module).
    WriteFS any // fs.FS for read, WritableFS for write
}
```

## Protocol flow composition

The root `rsyncfs/` package composes `protocol/` primitives into the full handshake.  Here is the composition for `Server.HandleConnection`:

```
1. s.Greeting.ApplyDefaults()
2. protocol.WriteGreeting(rw, s.Greeting)
3. protocol.ReadGreeting(rw)  -> clientGreeting
4. protocol.Negotiate(clientGreeting, s.Greeting) -> version, subProto, digest
5. protocol.ReadModuleRequest(rw) -> moduleName (#list or actual)
   if #list: protocol.WriteModuleList(rw, modules, version); return
6. if module.AuthCallback != nil: protocol.WriteAuthChallenge(rw, protocol.NewAuthChallenge())
                                  protocol.ReadAuthResponse(rw) -> username, responseHash
                                  compare against module.AuthCallback(username, digest, challenge)
                                  protocol.WriteAuthOK(rw)
   else: protocol.WriteAuthOK(rw)
7. protocol.ReadArgs(rw, version) -> args (a second list for protected arguments)
8. if version >= 30: compatFlags = protocol.ResolveCompatFlags(caps, clientInfo)
                     protocol.WriteCompatFlags(rw, compatFlags, version)
9. if CF_VARINT_FLIST_FLAGS: protocol.NegotiateAlgorithms(rw, checksums, compressions)
   else: protocol.DefaultAlgorithms(version)
10. if version < 23: start mux writer (the daemon muxes its output before
                      setup_protocol, so the seed goes out in an MSG_DATA frame)
    protocol.WriteChecksumSeed(muxWriter-or-rw, seed)
11. <- switch to multiplexed I/O: daemon->client channel always;
      client->daemon channel for proto >= 30 (mux reader)
12. refuse pushes; read the filter list; refuse unsupported options and filter
    rules (MSG_ERROR_XFER, then the failure ends the connection as below)
13. build the file list for the requested paths, and send it with its id lists
    and I/O errors; an empty list ends the connection here
14. <- phase exchange + selector loop
    for each phase:
        read selectors via muxReader (proto >= 30) or raw connection (proto < 30)
        for each selector with ItemTransfer (outside a dry run):
            read the generator's sum struct (sum head + block checksums)
            echo selector + sum head via muxWriter
            sendFile(muxWriter, file, version, seed)  -- delta stream + whole-file checksum
            (a file which cannot be read gets MSG_ERROR_XFER and MSG_NO_SEND instead)
        read NDX_DONE the same way
        echo NDX_DONE via muxWriter
15. <- stats exchange (daemon -> client: 3 longints/varlong30 always, 5 from proto 29)
16. <- final goodbye exchange from proto 24 (generator NDX_DONE; echo + second
    NDX_DONE from proto 31), answering any delete statistics
17. a failure at any step from 12 on, unless the transport failed or the client
    sent MSG_ERROR_EXIT itself (nothing is sent or waited for then): from proto
    31, except in the final goodbye, MSG_ERROR_EXIT with the status (2, or 4 for
    a refusal), then read and discard until the client answers in kind or hangs
    up (at most 16 MiB); otherwise wait 100 ms, as upstream does before it exits
    with a status, and return the error
```

And for one `Client` operation:

```
1. Dial(module)
2. greeting exchange: WriteGreeting, ReadGreeting, Negotiate
3. send module name; read the response: AUTHREQD (answer it), OK, or @ERROR
4. protocol.WriteArgs -- --server --sender <flags> . <module>/<path>
5. if version >= 30: protocol.ReadCompatFlags
6. if CF_VARINT_FLIST_FLAGS: protocol.NegotiateAlgorithms
   else: protocol.DefaultAlgorithms(version)
7. start the mux reader (before the seed below proto 23, after it otherwise);
   protocol.ReadChecksumSeed; start the mux writer from proto 30
8. send an empty filter list
9. read the file list, id lists, and I/O errors; reject unrequested names;
   an empty list is the end, since the daemon exits, so listen until it hangs up
   (a few log messages) rather than closing first
10. for file data: send a selector and a null sum head, read the echo (or learn
    the file was not sent), then stream the delta and verify the file checksum
11. phase exchange, stats, final goodbye; close
```

## Key design decisions

### Why `protocol/` is a separate package

The wire protocol details (varint encoding, compressed NDX, checksum algorithms, mux framing) are genuinely reusable.  A batch-mode rsync client, a protocol analyzer, or an rsync-over-gRPC shim can import `protocol/` without pulling in the `io/fs.FS` machinery.  The mux layer is even more standalone -- it's just a framing protocol.

### Why `Client` is the filesystem

Every operation needs a connection of its own, so there is no live state for a separate session type to hold.  Making the configuration itself the `fs.FS` leaves nothing to get out of sync, works the same in module and root mode, and is safe for concurrent use.

### Why `HandleConnection` takes `io.ReadWriter`, not `net.Conn`

The caller controls transport.  Tests use `rsyncfs.BufPipe()`, a bounded in-memory pipe, rather than `net.Pipe()` or `io.Pipe()` -- the latter two are zero-capacity (a write blocks until the peer reads), which deadlocks the rsync handshake where both sides write their greeting before reading the peer's.  A real transport (TCP, Unix socket, etc) provides the needed buffer capacity via its kernel buffer; `BufPipe` provides it in-process.  Production uses TCP.  SSH integration wraps an `ssh.Session`'s combined stdin/stdout.  No transport logic leaks into the library.

### Why auth is callback-based, not built-in

The library doesn't parse `secrets file` format or manage user databases.  The `AuthCallback` on the server and `AuthResponse` on the client let the caller plug in any authentication mechanism.  `PasswordAuth` provides the common case (standard rsync password+challenge digest).

### Why `Dial` instead of a dialer field

A function which receives the module name (or `""` for a listing) is more flexible than embedding `net.Dialer`: the caller can use TCP, Unix sockets, SSH sessions, or any custom transport.  It returns an `io.ReadWriteCloser` because the Client owns the connection from then on.

### Why no goroutines in the library

The library is synchronous and connection-oriented.  `HandleConnection` blocks until the connection is done, and each `Client` method blocks until it has its answer.  The caller manages concurrency (one goroutine per connection, connection pooling, etc).  This matches the goals.md constraint and keeps the API simple.

### Why no `context.Context` in the API

The library does not accept `context.Context` in any API method.  Three reasons:

- `Client` implements `fs.FS`, whose `Open(name string) (fs.File, error)` signature cannot take context.  Adding context to `HandleConnection()` while leaving `Open()` context-free creates an inconsistent API.
- The library has no internal goroutines.  Context is useful for cancelling background work; these methods block synchronously on I/O with nothing to cancel internally.
- Callers that need cancellation can close the underlying transport (e.g., `net.Conn.Close()`) to unblock the library's I/O calls, or wrap the blocking call in a goroutine with `select` on `ctx.Done()`.

If the library later adds internal goroutines (e.g., for concurrent transfers or background caching), context.Context can be evaluated at that point.  The goals.md constraint requires consulting before adding goroutines.

### Why the delta stream is in `protocol/`

The delta stream format (token references and literal data) is a pure wire protocol detail.  Exposing `ParseDeltaStream` and `WriteDeltaStream` lets callers implement custom delta strategies (partial transfer with a cache, or batch-mode sync with local file comparison).

### What's not in the protocol package

- **Filter list transfer** -- the filter rule format is complex and tightly coupled to rsync's exclude/include logic.  For now, this is handled in the root package.  If filter rules become important for tools beyond the FS use case, they can be extracted.
- **Stats exchange** -- simple varlong reads/writes, handled inline in the root package.
