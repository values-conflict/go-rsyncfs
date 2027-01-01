// Package mux implements the rsync multiplexed I/O framing protocol.
//
// Every frame is a 4-byte little-endian header followed by a variable-length payload:
//
//	bits [31..24] = MPLEX_BASE + msgCode (MPLEX_BASE = 7)
//	bits [23..0]  = payload length (max ~16MB per frame)
//
// The Writer and Reader provide transparent buffered I/O that matches upstream's iobuf model.
// Normal protocol data (selectors, sum_heads, deltas, file data) flows through Write()/Read(), which automatically batches into MSG_DATA frames.
// Control messages (MSG_SUCCESS, MSG_ERROR, etc.) use SendMsg()/RecvMsg().
package mux

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

const (
	mplexBase = 7

	// defaultBufSize matches upstream's IO_BUFFER_SIZE (32KB).
	defaultBufSize = 32 * 1024

	// maxXferDiags bounds how many of a peer's transfer errors are retained
	maxXferDiags = 100

	// MaxControlPayload is one more than the longest payload which a [Reader] takes from a control message, which is upstream's BIGPATHBUFLEN: it reads every log message and the name of a deleted file into a buffer of that size, and ends the connection for one which does not fit.  Everything but MSG_DATA is far shorter in practice, so a peer's claim of megabytes is a protocol error which costs no memory.  A [Writer] puts no such limit on what it sends, so a sender which means to keep a real peer from aborting has to keep to it itself.
	MaxControlPayload = 4096 + 1024

	// readStep is how much of a long frame a [Reader] takes in at a time: the length which a peer claims never sizes the memory held for it, which only grows as the bytes arrive
	readStep = 64 * 1024
)

// ErrPayloadTooLarge is returned by a [Writer] for a payload which would not fit the 24-bit length field of a frame header (2^24-1 bytes, about 16MB), and is wrapped by the error of a [Reader] which meets a control message longer than [MaxControlPayload].
var ErrPayloadTooLarge = errors.New("payload exceeds maximum frame size")

// ErrPeerExit is the error of a [Reader] which reaches the peer's MSG_ERROR_EXIT, its word that it is ending the conversation.
var ErrPeerExit = errors.New("peer reported an error exit")

// Message codes matching upstream rsync enum msgcode.
const (
	MsgData        uint8 = 0   // raw data on the multiplexed stream
	MsgErrorXfer   uint8 = 1   // remote logging -- transfer error message
	MsgInfo        uint8 = 2   // remote logging -- informational log message
	MsgError       uint8 = 3   // protocol-30 remote logging -- error
	MsgWarning     uint8 = 4   // protocol-30 remote logging -- warning
	MsgErrorSocket uint8 = 5   // sibling logging -- socket error
	MsgLog         uint8 = 6   // sibling logging -- log-only message
	MsgClient      uint8 = 7   // never transmitted (server converts to MsgInfo)
	MsgErrorUTF8   uint8 = 8   // sibling logging -- UTF-8 conversion error
	MsgRedo        uint8 = 9   // reprocess indicated flist index; payload is int32 LE
	MsgStats       uint8 = 10  // message has stats data for generator; payload is int64 total_read
	MsgBlockStats  uint8 = 11  // message has block-level stats for sender; payload is int64 touched_blocks_4k (proto >= 33)
	MsgIOError     uint8 = 22  // the sending side had an I/O error; payload is int32 bitmask
	MsgIOTimeout   uint8 = 33  // tell client about a daemon's timeout value; payload is int32 seconds
	MsgNoop        uint8 = 42  // do-nothing message (legacy protocol-30 only); zero-length payload
	MsgErrorExit   uint8 = 86  // synchronize an error exit (siblings and protocol >= 31)
	MsgSuccess     uint8 = 100 // successfully updated indicated flist index; payload is int32 ndx
	MsgDeleted     uint8 = 101 // successfully deleted a file on receiving side; payload is filename text
	MsgNoSend      uint8 = 102 // sender failed to open a requested file; payload is int32 ndx
)

// Writer wraps an [io.Writer] with multiplexed frame encoding.
//
// Normal data is accumulated via Write() and sent as MSG_DATA frames on Flush().
// Control messages use SendMsg(), which flushes pending data first.
//
// The buffer is bounded by the writer's configured size (default 32KB matching upstream's IO_BUFFER_SIZE).  When Write() would exceed this limit, the buffer is flushed automatically.  This prevents unbounded memory growth during large file transfers and ensures the remote end receives data incrementally.
type Writer struct {
	w       io.Writer
	buf     bytes.Buffer // accumulates raw writes for batching into MSG_DATA frames
	bufSize int          // max buffer size before auto-flush (0 = unlimited)
	err     error        // the first failure to write to w, which every later call returns: a frame which went out in part leaves the stream with no place for another to start
}

// NewWriter returns a Writer which frames what it is given for w.  A failure to write to w is final: every call after it returns the same error.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w, bufSize: defaultBufSize}
}

// SetBufferSize sets the maximum buffer size before auto-flush.
// A value of 0 disables auto-flush (buffer grows unbounded).
// The default is 32KB, matching upstream's IO_BUFFER_SIZE.
func (w *Writer) SetBufferSize(size int) {
	w.bufSize = size
}

// Write accumulates raw bytes.  They will be sent as MSG_DATA on Flush().
// This matches upstream's write_buf() behavior -- the caller never sees mux headers.
// Multiple small Writes are batched into larger frames for efficiency.
// If the buffer is full, it is flushed before more data is written, keeping buffered memory bounded by the configured buffer size.
func (w *Writer) Write(p []byte) (n int, err error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.bufSize == 0 {
		return w.buf.Write(p)
	}

	for len(p) > 0 {
		if w.buf.Len() >= w.bufSize {
			if err := w.Flush(); err != nil {
				return n, err
			}
		}
		remaining := w.bufSize - w.buf.Len()
		chunk := p
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		wn, err := w.buf.Write(chunk)
		n += wn
		if err != nil {
			return n, err
		}
		p = p[wn:]
	}
	return n, nil
}

// Flush sends accumulated data as MSG_DATA frame(s).
// If the buffer is empty, Flush is a no-op.
func (w *Writer) Flush() error {
	if w.err != nil {
		return w.err
	}
	if w.buf.Len() == 0 {
		return nil
	}
	data := w.buf.Bytes()
	w.buf.Reset()

	// Split into chunks of max frame size
	maxPayload := 0xFFFFFF
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxPayload {
			chunk = chunk[:maxPayload]
		}
		if err := w.writeFrame(MsgData, chunk); err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

// SendMsg sends a non-DATA message (MSG_SUCCESS, MSG_ERROR, etc.).
// It flushes any pending buffered data first, ensuring MSG_DATA frames precede control messages.
// This matches upstream's send_msg() behavior.
func (w *Writer) SendMsg(code uint8, payload []byte) error {
	if err := w.Flush(); err != nil {
		return err
	}
	return w.writeFrame(code, payload)
}

// writeFrame writes a single mux frame to the underlying writer.
// Header format: 4-byte LE int32 with high byte = MPLEX_BASE + code, low 24 bits = length.
// This matches upstream's SIVAL(hdr, 0, ((MPLEX_BASE+code)<<24) + len) format.
// The header and payload are combined into a single write to avoid TCP segmentation issues where the peer might process the header before the payload arrives.
func (w *Writer) writeFrame(code uint8, payload []byte) error {
	if len(payload) > 0xFFFFFF {
		return ErrPayloadTooLarge
	}

	// combine header and payload into a single write; the header is a LE int32: high byte = code, low 24 bits = length
	combined := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(combined, uint32(mplexBase+code)<<24|uint32(len(payload)))
	if len(payload) > 0 {
		copy(combined[4:], payload)
	}
	if _, err := w.w.Write(combined); err != nil {
		w.err = err
		return err
	}
	return nil
}

// Reader reads multiplexed frames from an [io.Reader].
//
// Normal data is read via Read(), which transparently fetches MSG_DATA frames.
// Control messages use RecvMsg().
type Reader struct {
	r   io.Reader
	buf bytes.Buffer // accumulated payload from MSG_DATA frames

	// LogSink, if set, receives every log-level control frame the peer emits
	// (MsgInfo, MsgError, MsgWarning, and the sibling log codes).  MsgErrorXfer
	// frames are not delivered here -- they are accumulated and attached to the
	// error when the stream fails instead (see [XferError]); MsgNoop frames are
	// ignored entirely.  The text is the wire payload verbatim (typically
	// already newline-terminated), so log it with `log.Print` or `fmt.Fprint`
	// rather than a `*ln` variant, which would add a second newline.
	LogSink func(code uint8, text string)

	// xferDiags accumulates MsgErrorXfer payloads in the order received; they
	// are attached to a read error when the stream truncates (upstream's
	// rwrite() latches them into got_xfer_error, which drives the exit status)
	xferDiags []string

	// ioError is the union of the peer's MsgIOError payloads
	ioError uint32
}

// NewReader returns a Reader which unwraps the frames read from r.
func NewReader(r io.Reader) *Reader { return &Reader{r: r} }

// IOError returns the union of the I/O error bits the peer has reported in MsgIOError frames so far.  The bits are as sent, so mask them with protocol.IOERRValidMask before trusting them.
func (r *Reader) IOError() uint32 { return r.ioError }

// XferError is returned by [Reader.Read] and [Reader.ReadDataChunk] when the stream fails after the peer emitted one or more MSG_ERROR_XFER frames.  It carries the peer's transfer-error messages so a bare EOF / truncated-stream error names the daemon's actual diagnostic instead of "unexpected EOF".
type XferError struct {
	Err   error    // the underlying read error (io.EOF, io.ErrUnexpectedEOF, ...)
	Diags []string // the peer's MSG_ERROR_XFER payloads, in order
}

// cleanDiags trims the wire log-line terminator from each diagnostic so the composed message reads cleanly; Diagnostics() still returns the raw payloads.
func cleanDiags(diags []string) []string {
	out := make([]string, len(diags))
	for i, d := range diags {
		out[i] = strings.TrimRight(d, "\r\n")
	}
	return out
}

func (e *XferError) Error() string {
	s := "transfer interrupted"
	if e.Err != nil {
		s = e.Err.Error()
	}
	diags := cleanDiags(e.Diags)
	switch len(diags) {
	case 0:
		return s
	case 1:
		return s + ": " + diags[0]
	default:
		return s + ": " + strconv.Itoa(len(diags)) + " peer transfer errors: " + strings.Join(diags, "; ")
	}
}

func (e *XferError) Unwrap() error { return e.Err }

// Diagnostics returns the peer's MSG_ERROR_XFER payloads, in order.
func (e *XferError) Diagnostics() []string { return e.Diags }

// XferDiagnostics returns the peer's MSG_ERROR_XFER payloads accumulated so far, in order (nil if none).  Callers use it to annotate a non-read failure -- like a checksum mismatch -- with the daemon's actual diagnostic, matching the automatic [XferError] wrapping of read failures.
func (r *Reader) XferDiagnostics() []string {
	return slices.Clone(r.xferDiags)
}

// WithXferDiags wraps err with the peer's accumulated MSG_ERROR_XFER diagnostics, so a non-read failure -- like a checksum mismatch -- carries the daemon's actual reason, matching how [Reader.Read] wraps read failures.
// err is returned unchanged when no diagnostics have accumulated.
func (r *Reader) WithXferDiags(err error) error {
	return r.fail(err)
}

// fail wraps a read error with any accumulated peer transfer-error diagnostics so the daemon's actual message is attached to a bare EOF / truncated stream; a nil error or an empty diagnostic list passes through unchanged.
func (r *Reader) fail(err error) error {
	if err == nil || len(r.xferDiags) == 0 {
		return err
	}
	return &XferError{Err: err, Diags: slices.Clone(r.xferDiags)}
}

// ReadDataChunk reads the next MSG_DATA frame's payload as a single chunk.
// Returns the payload bytes without blocking for more frames.
// This is useful for reading bounded messages like file lists where the caller needs to know the frame boundary.
func (r *Reader) ReadDataChunk() ([]byte, error) {
	// drain any buffered data first
	combined := bytes.Clone(r.buf.Bytes())
	r.buf.Reset()

	payload, err := r.nextData()
	if err != nil {
		return nil, err
	}
	if len(combined) > 0 {
		return append(combined, payload...), nil
	}
	return payload, nil
}

// Read from the transparent buffer.  Fetches more MSG_DATA frames as needed.
// This matches upstream's read_buf() behavior -- the caller never sees mux headers.
// Control frames a peer may send at any moment (logging, MsgNoop, MsgIOError, MsgIOTimeout) are absorbed as upstream's read_a_msg() absorbs them, and never interrupt the data stream.  MsgErrorExit fails the read.  Any other message is consumed and returned as an [*UnexpectedMsgError], after which reading may continue.  A failure which follows accumulated MSG_ERROR_XFER frames is a [*XferError].
// Returns io.EOF only when the underlying reader returns EOF with no buffered data.
func (r *Reader) Read(p []byte) (n int, err error) {
	for r.buf.Len() == 0 {
		payload, err := r.nextData()
		if err != nil {
			return 0, err
		}
		r.buf.Write(payload)
	}
	return r.buf.Read(p)
}

// nextData reads frames until the next MSG_DATA payload, absorbing in-band control frames.
func (r *Reader) nextData() ([]byte, error) {
	for {
		code, payload, err := r.readFrame()
		if err != nil {
			return nil, r.fail(err)
		}
		switch code {
		case MsgData:
			return payload, nil
		case MsgErrorXfer:
			if len(r.xferDiags) < maxXferDiags {
				r.xferDiags = append(r.xferDiags, string(payload))
			}
		case MsgInfo, MsgError, MsgWarning, MsgErrorSocket, MsgLog, MsgClient, MsgErrorUTF8:
			if r.LogSink != nil {
				r.LogSink(code, string(payload))
			}
		case MsgNoop, MsgIOTimeout:
			// keep-alives, and a daemon advertising its timeout: deadlines are the transport owner's business
		case MsgIOError:
			if len(payload) != 4 {
				return nil, r.fail(fmt.Errorf("invalid MSG_IO_ERROR length %d", len(payload)))
			}
			r.ioError |= binary.LittleEndian.Uint32(payload)
		case MsgErrorExit:
			return nil, r.fail(ErrPeerExit)
		default:
			return nil, r.fail(&UnexpectedMsgError{Code: code, Payload: payload})
		}
	}
}

// RecvMsg reads a non-DATA message (MSG_SUCCESS, MSG_ERROR, etc.).
// It skips any pending MSG_DATA data and any MSG_DATA frames on the wire.
func (r *Reader) RecvMsg() (code uint8, payload []byte, err error) {
	// Discard any pending MSG_DATA data in buffer
	r.buf.Reset()

	// skip MSG_DATA frames until we find a non-DATA message
	for {
		code, payload, err = r.readFrame()
		if err != nil {
			return 0, nil, err
		}
		if code != MsgData {
			return code, payload, nil
		}
		// skip this MSG_DATA frame, read next
	}
}

// readFrame reads a single mux frame from the underlying reader.
func (r *Reader) readFrame() (code uint8, payload []byte, err error) {
	var hdr [4]byte
	if _, err = io.ReadFull(r.r, hdr[:]); err != nil {
		return 0, nil, err
	}

	// header is a LE int32: high byte = MPLEX_BASE + code, low 24 bits = length
	tag := binary.LittleEndian.Uint32(hdr[:])
	if tag>>24 < mplexBase {
		return 0, nil, fmt.Errorf("invalid multiplex tag %#08x", tag)
	}
	code = uint8(tag>>24) - mplexBase
	payloadLen := int(tag & 0xFFFFFF)

	// upstream ends the connection for a control message which does not fit its buffer, and so does this, before any of it is read
	if code != MsgData && payloadLen >= MaxControlPayload {
		return 0, nil, fmt.Errorf("multiplexing overflow %d:%d: %w", code, payloadLen, ErrPayloadTooLarge)
	}

	if payload, err = readPayload(r.r, payloadLen); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return code, payload, nil
}

// readPayload reads exactly n bytes from r.  A long payload is taken in steps, so that a peer which claims 16MB and sends nothing holds no more memory than it has sent.
func readPayload(r io.Reader, n int) ([]byte, error) {
	if n <= readStep {
		payload := make([]byte, n)
		if n > 0 {
			if _, err := io.ReadFull(r, payload); err != nil {
				return nil, err
			}
		}
		return payload, nil
	}
	payload := make([]byte, 0, readStep)
	for len(payload) < n {
		step := min(readStep, n-len(payload))
		payload = slices.Grow(payload, step)[:len(payload)+step]
		if _, err := io.ReadFull(r, payload[len(payload)-step:]); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

// UnexpectedMsgError is returned by [Reader.Read] and [Reader.ReadDataChunk] for a control message which the data stream cannot absorb by itself, such as MsgNoSend.
type UnexpectedMsgError struct {
	Code    uint8
	Payload []byte
}

func (e *UnexpectedMsgError) Error() string {
	return "unexpected multiplexed message code " + strconv.Itoa(int(e.Code))
}
