package protocol

import (
	"crypto/sha1"
	"io"
)

// MaxPathLen is the longest filename the parser will accept, mirroring upstream MAXPATHLEN (rsync.h).  recv_file_entry's overflow guard rejects a name whose reassembled length would exceed it, so a peer cannot make us allocate a giant name buffer from a crafted length field.
const MaxPathLen = 4096

// FlistEntry is a parsed file list entry.
type FlistEntry struct {
	Name       string
	Mode       uint32 // raw wire mode (S_IFDIR | 0755, etc)
	Size       int64
	Mtime      int64 // seconds
	ModNsec    int32 // nanoseconds (proto >= 31, 0 if not present)
	Atime      int64 // seconds (only if atimes enabled)
	UID        int32
	GID        int32
	UserName   string // only if XmitUserNameFollows
	GroupName  string // only if XmitGroupNameFollows
	RdevMajor  uint32 // for devices
	RdevMinor  uint32 // for devices
	LinkTarget string // for symlinks

	// Hard link group (proto >= 30), as a reader reports it: Hlinked marks a
	// member, and HlinkNdx is the index of the group's first entry (which on
	// that entry is its own), as numbered by the reader's file list.
	Hlinked  bool
	HlinkNdx int32
	// Hard link identity: the link count and the device/inode pair.  A writer
	// decides from these (with the protocol version and preserve_hard_links)
	// how to say which entries are links; a reader only has them below
	// proto 30.
	Nlink int64
	Dev   int64
	Ino   int64
	// Checksum for always_checksum files
	Checksum []byte

	// Directory classification (upstream FLAG_TOP_DIR / FLAG_NO_CONTENT_DIR,
	// carried by XMIT_TOP_DIR / XMIT_NO_CONTENT_DIR).  Only meaningful for
	// directory entries: below proto 30 a TOP_DIR bit on a non-directory is
	// just a non-zero placeholder and is not read back as a flag.
	TopDir       bool // the transfer's root directory
	NoContentDir bool // proto >= 30: contents are not in this list
}

// carriesRdev reports whether an entry of this mode has device number fields: devices when they are preserved, and below protocol 31 also FIFOs and sockets when specials are (upstream send_file_entry and recv_file_entry).
func carriesRdev(mode uint32, version int, devices, specials bool) bool {
	switch mode & 0o170000 {
	case 0o020000, 0o060000:
		return devices
	case 0o010000, 0o140000:
		return specials && version < 31
	}
	return false
}

// flistChecksumLen is the number of bytes of each always_checksum value in a file list: the whole of a digest of the negotiated type, except that below protocol 21 (CSUM_MD4_ARCHAIC) the list carries only two bytes.
//
// Source: .upstream/checksum.c:240, `return flist_csum ? 2 : MD4_DIGEST_LEN;`.
func flistChecksumLen(version int, digest string) int {
	switch {
	case version < 21:
		return 2
	case digest == "sha1":
		return sha1.Size
	}
	return 16 // md4 and md5
}

// packRdev packs a device major/minor pair into the legacy 32-bit dev_t layout used by the pre-28 device encoding (major in the high bits).
func packRdev(major, minor uint32) uint32 {
	return (major << 8) | (minor & 0xFF)
}

// commonPrefixLen returns the length of the common prefix between a and b, capped at 255.
func commonPrefixLen(a, b string) int {
	m := len(a)
	if len(b) < m {
		m = len(b)
	}
	if m > 255 {
		m = 255
	}
	for i := 0; i < m; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return m
}

// readByte reads a single byte from r.
func readByte(r io.Reader) (byte, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

// writeByte writes a single byte to w.
func writeByte(w io.Writer, b byte) error {
	_, err := w.Write([]byte{b})
	return err
}
