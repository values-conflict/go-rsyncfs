package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// FlistReader reads file list entries from a byte stream.
type FlistReader struct {
	r                 io.Reader
	version           int
	varintFlistFlags  bool
	hasAtimes         bool
	preserveUID       bool
	preserveGID       bool
	preserveDevices   bool
	preserveSpecials  bool
	preserveLinks     bool
	preserveHardlinks bool
	alwaysChecksum    bool
	checksumDigest    string // of the always_checksum values; "" means md4 or md5
	incRecurse        bool
	used              int                  // entries read so far; the hlink reference bound
	hlinkHeads        map[int32]FlistEntry // the first entry of each hard link group, by index
	ioError           int                  // union of the I/O error bits carried by the end-of-list marker
	lastMode          uint32
	lastUID           int32
	lastGID           int32
	lastMtime         int64
	lastAtime         int64
	lastRdevMajor     uint32
	lastName          string
	lastDev           int64 // proto 28-29 hard link dev tracking
}

// NewFlistReader creates a new FlistReader.
func NewFlistReader(r io.Reader, version int, varintFlistFlags bool) *FlistReader {
	return &FlistReader{
		r:                 r,
		version:           version,
		varintFlistFlags:  varintFlistFlags,
		preserveUID:       true,
		preserveGID:       true,
		preserveDevices:   true,
		preserveSpecials:  true,
		preserveLinks:     true,
		preserveHardlinks: true,
	}
}

// SetAtimes enables reading atime fields.
func (r *FlistReader) SetAtimes(enabled bool) { r.hasAtimes = enabled }

// SetPreserveUID controls whether UID fields are read.
func (r *FlistReader) SetPreserveUID(enabled bool) { r.preserveUID = enabled }

// SetPreserveGID controls whether GID fields are read.
func (r *FlistReader) SetPreserveGID(enabled bool) { r.preserveGID = enabled }

// SetPreserveSpecials controls whether the rdev fields of FIFOs and sockets, which protocols below 31 send, are read.
func (r *FlistReader) SetPreserveSpecials(enabled bool) { r.preserveSpecials = enabled }

// SetPreserveDevices controls whether device fields are read.
func (r *FlistReader) SetPreserveDevices(enabled bool) { r.preserveDevices = enabled }

// SetPreserveLinks controls whether symlink targets are read.
func (r *FlistReader) SetPreserveLinks(enabled bool) { r.preserveLinks = enabled }

// SetPreserveHardlinks controls whether hard link fields are read.
func (r *FlistReader) SetPreserveHardlinks(enabled bool) { r.preserveHardlinks = enabled }

// SetAlwaysChecksum controls whether checksum fields are read.
func (r *FlistReader) SetAlwaysChecksum(enabled bool) { r.alwaysChecksum = enabled }

// SetChecksumDigest names the digest of the always_checksum values, which is the negotiated one of [SupportedChecksums].  It only needs saying when that is not md4 or md5, whose lengths are the same.
func (r *FlistReader) SetChecksumDigest(digest string) { r.checksumDigest = digest }

// SetIncRecurse selects the numbering of the first file list of an incremental recursion, which starts at 1 rather than 0.  Hard link references are in terms of that numbering.
//
// Source: .upstream/flist.c, `flist->ndx_start = flist->flist_num = inc_recurse ? 1 : 0;`.
func (r *FlistReader) SetIncRecurse(enabled bool) { r.incRecurse = enabled }

// IOError returns the I/O error bits (IOERR*) which the sender reported in the end-of-list marker.  Non-zero means the list may be missing entries.  Below proto 30 the sender reports them after the id lists instead, outside this reader's view.
func (r *FlistReader) IOError() int { return r.ioError }

// errEndOfList is [FlistReader.readEntry]'s signal that it consumed a complete end-of-list marker.
var errEndOfList = errors.New("end of file list")

// ReadEntry reads the next file list entry.  Returns io.EOF after the end-of-list marker; a stream which ends anywhere else is an error wrapping io.ErrUnexpectedEOF.
func (r *FlistReader) ReadEntry() (*FlistEntry, error) {
	entry, err := r.readEntry()
	switch {
	case err == errEndOfList:
		return nil, io.EOF
	case errors.Is(err, io.EOF):
		// the underlying error's text may carry the peer's diagnostics, but it must no longer match io.EOF
		return nil, fmt.Errorf("truncated file list (%v): %w", err, io.ErrUnexpectedEOF)
	}
	return entry, err
}

func (r *FlistReader) readEntry() (*FlistEntry, error) {
	xflags, err := r.readXflags()
	if err != nil {
		return nil, err
	}
	// the end of the list, with the sender's I/O error bits in whichever of the shapes upstream write_end_of_flist uses
	var ioError int32
	switch {
	case r.varintFlistFlags && xflags == 0:
		ioError, err = ReadVarint(r.r)
	case !r.varintFlistFlags && r.version >= 30 && xflags == XmitExtendedFlags|XmitIoErrorEndlist:
		ioError, err = ReadVarint(r.r)
	case xflags == 0:
	default:
		return r.readEntryBody(xflags)
	}
	if err != nil {
		return nil, err
	}
	r.ioError |= int(ioError) & IOERRValidMask
	return nil, errEndOfList
}

// readEntryBody reads the fields of an entry which follow its flags.
func (r *FlistReader) readEntryBody(xflags int) (*FlistEntry, error) {
	var err error
	entry := &FlistEntry{}

	// name: prefix match + suffix
	l1 := 0
	if xflags&XmitSameName != 0 {
		b, err := readByte(r.r)
		if err != nil {
			return nil, err
		}
		l1 = int(b)
	}

	var l2 int
	if xflags&XmitLongName != 0 {
		v, err := readVarint30(r.r, r.version)
		if err != nil {
			return nil, err
		}
		l2 = int(v)
	} else {
		b, err := readByte(r.r)
		if err != nil {
			return nil, err
		}
		l2 = int(b)
	}

	// upstream recv_file_entry's overflow guard: the name (with its terminator) must fit in MAXPATHLEN, and the shared prefix cannot be longer than the name it is shared with
	if l2 < 0 || l2 >= MaxPathLen-l1 || l1 > len(r.lastName) {
		return nil, fmt.Errorf("overflow: xflags=0x%x l1=%d l2=%d", xflags, l1, l2)
	}

	suffix := make([]byte, l2)
	if l2 > 0 {
		if _, err := io.ReadFull(r.r, suffix); err != nil {
			return nil, err
		}
	}
	entry.Name = r.lastName[:l1] + string(suffix)
	r.lastName = entry.Name

	// from protocol 30 on a hard link group is identified by the index of its first entry, and the others are abbreviated to a name and that index; without preserveHardlinks the flags are ignored, the way upstream gates FLAG_HLINKED: honoring a peer's flag would desync the whole stream
	if r.version >= 30 && r.preserveHardlinks && xflags&XmitHlinked != 0 {
		entry.Hlinked = true
		entry.HlinkNdx = r.firstIndex() + int32(r.used)
		if xflags&XmitHlinkFirst == 0 {
			return r.readHlinkReference(entry, xflags)
		}
	}

	// file size: longint below proto 30, varlong30 from there on
	if r.version < 30 {
		entry.Size, err = ReadLongInt(r.r)
	} else {
		entry.Size, err = ReadVarlong(r.r, 3)
	}
	if err != nil {
		return nil, err
	}

	// mtime
	if xflags&XmitSameTime == 0 {
		if r.version >= 30 {
			entry.Mtime, err = ReadVarlong(r.r, 4)
			if err != nil {
				return nil, err
			}
		} else {
			v, err := ReadUint32(r.r)
			if err != nil {
				return nil, err
			}
			entry.Mtime = int64(v)
		}
		r.lastMtime = entry.Mtime
	} else {
		entry.Mtime = r.lastMtime
	}

	// mod_nsec (proto >= 31)
	if xflags&XmitModNsec != 0 {
		entry.ModNsec, err = ReadVarint(r.r)
		if err != nil {
			return nil, err
		}
	}

	// mode
	if xflags&XmitSameMode == 0 {
		v, err := ReadUint32(r.r)
		if err != nil {
			return nil, err
		}
		entry.Mode = v
		r.lastMode = v
	} else {
		entry.Mode = r.lastMode
	}

	// mode type validation (upstream recv_file_entry): reject type bits that are not one of the standard file types, so garbage modes cannot propagate into the file-type checks below unpredictably (mode 0 is the --delete-missing-args placeholder, which we never generate but still accept as inert; a Solaris door, 0o150000, and an event port or BSD whiteout, 0o160000, are file types which upstream only skips, so they are accepted here and the Client shows them as irregular)
	if entry.Mode != 0 {
		switch entry.Mode & 0o170000 {
		case 0o100000, 0o040000, 0o120000, 0o020000, 0o060000, 0o010000, 0o140000, 0o150000, 0o160000:
		default:
			return nil, fmt.Errorf("invalid file mode %#o for %s", entry.Mode, entry.Name)
		}
	}

	if err := checkRoot(entry); err != nil {
		return nil, err
	}

	// directory classification (upstream sets these flags only for S_ISDIR entries; on non-dirs the TOP_DIR bit is a non-zero placeholder below proto 30)
	if (entry.Mode & 0o170000) == 0o040000 {
		entry.TopDir = xflags&XmitTopDir != 0
		entry.NoContentDir = xflags&XmitNoContentDir != 0
	}

	// atime
	if r.hasAtimes && (entry.Mode&0o170000) != 0o040000 && xflags&XmitSameAtime == 0 {
		entry.Atime, err = ReadVarlong(r.r, 4)
		if err != nil {
			return nil, err
		}
		r.lastAtime = entry.Atime
	} else if r.hasAtimes && (entry.Mode&0o170000) != 0o040000 {
		entry.Atime = r.lastAtime
	}

	// uid
	if r.preserveUID && xflags&XmitSameUID == 0 {
		if r.version >= 30 {
			entry.UID, err = ReadVarint(r.r)
			if err != nil {
				return nil, err
			}
			if xflags&XmitUserNameFollows != 0 {
				b, err := readByte(r.r)
				if err != nil {
					return nil, err
				}
				nameData := make([]byte, b)
				if b > 0 {
					if _, err := io.ReadFull(r.r, nameData); err != nil {
						return nil, err
					}
				}
				entry.UserName = string(nameData)
			}
		} else {
			v, err := ReadUint32(r.r)
			if err != nil {
				return nil, err
			}
			entry.UID = int32(v)
		}
		r.lastUID = entry.UID
	} else if r.preserveUID {
		entry.UID = r.lastUID
	}

	// gid
	if r.preserveGID && xflags&XmitSameGID == 0 {
		if r.version >= 30 {
			entry.GID, err = ReadVarint(r.r)
			if err != nil {
				return nil, err
			}
			if xflags&XmitGroupNameFollows != 0 {
				b, err := readByte(r.r)
				if err != nil {
					return nil, err
				}
				nameData := make([]byte, b)
				if b > 0 {
					if _, err := io.ReadFull(r.r, nameData); err != nil {
						return nil, err
					}
				}
				entry.GroupName = string(nameData)
			}
		} else {
			v, err := ReadUint32(r.r)
			if err != nil {
				return nil, err
			}
			entry.GID = int32(v)
		}
		r.lastGID = entry.GID
	} else if r.preserveGID {
		entry.GID = r.lastGID
	}

	// device rdev
	hasRdev := carriesRdev(entry.Mode, r.version, r.preserveDevices, r.preserveSpecials)
	if hasRdev {
		if r.version < 28 {
			// the full packed dev_t as a single int32
			if xflags&XmitSameRdevPre28 == 0 {
				v, err := ReadUint32(r.r)
				if err != nil {
					return nil, err
				}
				entry.RdevMajor = v >> 8
				entry.RdevMinor = v & 0xFF
			}
		} else if r.version < 30 {
			if xflags&XmitSameRdevMajor == 0 {
				v, err := ReadUint32(r.r)
				if err != nil {
					return nil, err
				}
				entry.RdevMajor = v
			} else {
				entry.RdevMajor = r.lastRdevMajor
			}
			if xflags&XmitRdevMinor8Pre30 != 0 {
				b, err := readByte(r.r)
				if err != nil {
					return nil, err
				}
				entry.RdevMinor = uint32(b)
			} else {
				v, err := ReadUint32(r.r)
				if err != nil {
					return nil, err
				}
				entry.RdevMinor = v
			}
		} else {
			if xflags&XmitSameRdevMajor == 0 {
				v, err := ReadVarint(r.r)
				if err != nil {
					return nil, err
				}
				entry.RdevMajor = uint32(v)
			} else {
				entry.RdevMajor = r.lastRdevMajor
			}
			v, err := ReadVarint(r.r)
			if err != nil {
				return nil, err
			}
			entry.RdevMinor = uint32(v)
		}
	}

	// symlink target -- length is varint30: an int32 below proto 30, a varint from there on
	isSymlink := (entry.Mode & 0o170000) == 0o120000
	if r.preserveLinks && isSymlink {
		var lenVal int32
		if r.version < 30 {
			v, e := ReadInt32(r.r)
			if e != nil {
				return nil, e
			}
			lenVal = v
		} else {
			v, e := ReadVarint(r.r)
			if e != nil {
				return nil, e
			}
			lenVal = v
		}
		if lenVal < 0 || lenVal >= MaxPathLen {
			return nil, fmt.Errorf("overflow: symlink target length %d for %s", lenVal, entry.Name)
		}
		if lenVal > 0 {
			targetData := make([]byte, lenVal)
			if _, err := io.ReadFull(r.r, targetData); err != nil {
				return nil, err
			}
			entry.LinkTarget = string(targetData)
		}
	}

	// hard link dev/ino (proto < 30); below proto 28 every regular file carries the pair unconditionally; proto 28-29 only the flagged entries do; the dev is only an identity to match entries by, and is kept as it was transmitted (3.x senders add 1 so that it is never zero)
	isReg := (entry.Mode & 0o170000) == 0o100000
	// gated on preserveHardlinks the way upstream gates FLAG_HLINKED:
	// the peer's XMIT_HLINKED flag without -H on our side is ignored, so the dev/ino pair it would carry is never read and the stream stays in sync
	readHlink := r.version < 30 && r.preserveHardlinks &&
		((r.version < 28 && isReg) ||
			(r.version >= 28 && xflags&XmitHlinked != 0))
	if readHlink {
		if r.version < 26 {
			v1, err := ReadUint32(r.r)
			if err != nil {
				return nil, err
			}
			v2, err := ReadUint32(r.r)
			if err != nil {
				return nil, err
			}
			entry.Dev = int64(v1)
			entry.Ino = int64(v2)
		} else {
			if xflags&XmitSameDevPre30 == 0 {
				entry.Dev, err = ReadLongInt(r.r)
				if err != nil {
					return nil, err
				}
				r.lastDev = entry.Dev
			} else {
				entry.Dev = r.lastDev
			}
			entry.Ino, err = ReadLongInt(r.r)
			if err != nil {
				return nil, err
			}
		}
	}

	// checksum (always_checksum) -- proto < 28 sent a (null) checksum for every entry, not just regular files
	if r.alwaysChecksum && ((entry.Mode&0o170000) == 0o100000 || r.version < 28) {
		csum := make([]byte, flistChecksumLen(r.version, r.checksumDigest))
		if _, err := io.ReadFull(r.r, csum); err != nil {
			return nil, err
		}
		entry.Checksum = csum
	}

	if entry.Hlinked {
		if r.hlinkHeads == nil {
			r.hlinkHeads = make(map[int32]FlistEntry)
		}
		head := *entry
		head.Checksum = bytes.Clone(entry.Checksum)
		r.hlinkHeads[entry.HlinkNdx] = head
	}

	r.used++
	return entry, nil
}

// checkRoot is upstream recv_file_entry's transfer-root guard: "." is the synthetic transfer root, and reinterpreting it as a file lets downstream code index a directory slot that was never filled.
func checkRoot(entry *FlistEntry) error {
	if (entry.Name == "." || entry.Name == "/.") && entry.Mode&0o170000 != 0o040000 {
		return fmt.Errorf("rejecting non-directory transfer-root entry: %s", entry.Name)
	}
	return nil
}

// readXflags reads the xmit flags according to protocol version.
// Returns 0 for end-of-list marker.
func (r *FlistReader) readXflags() (int, error) {
	if r.varintFlistFlags {
		v, err := ReadVarint(r.r)
		if err != nil {
			return 0, err
		}
		return int(v), nil
	}

	b, err := readByte(r.r)
	if err != nil {
		return 0, err
	}
	if b == 0 {
		return 0, nil // end-of-list
	}

	if r.version >= 28 && b&XmitExtendedFlags != 0 {
		high, err := readByte(r.r)
		if err != nil {
			return 0, err
		}
		return int(b) | int(high)<<8, nil
	}

	return int(b), nil
}
