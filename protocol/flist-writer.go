package protocol

import (
	"fmt"
	"io"
)

// FlistWriter writes file list entries to a writer.
type FlistWriter struct {
	w                 io.Writer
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
	id0Names          bool
	safeFlist         bool
	lastMode          uint32
	lastUID           int32
	lastGID           int32
	lastMtime         int64
	lastAtime         int64
	lastRdevMajor     uint32
	lastDev           int64 // proto 28-29 hard link dev tracking
	lastName          string
	used              int32                 // entries written
	hlinkHeads        map[hlinkID]hlinkHead // proto 30+ hard link groups
}

// NewFlistWriter creates a new FlistWriter.
func NewFlistWriter(w io.Writer, version int, varintFlistFlags bool) *FlistWriter {
	return &FlistWriter{
		w:                 w,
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

// SetAtimes enables writing atime fields.
func (w *FlistWriter) SetAtimes(enabled bool) { w.hasAtimes = enabled }

// SetPreserveUID controls whether UID fields are written.
func (w *FlistWriter) SetPreserveUID(enabled bool) { w.preserveUID = enabled }

// SetPreserveGID controls whether GID fields are written.
func (w *FlistWriter) SetPreserveGID(enabled bool) { w.preserveGID = enabled }

// SetPreserveSpecials controls whether the rdev fields of FIFOs and sockets, which protocols below 31 send, are written.
func (w *FlistWriter) SetPreserveSpecials(enabled bool) { w.preserveSpecials = enabled }

// SetPreserveDevices controls whether device fields are written.
func (w *FlistWriter) SetPreserveDevices(enabled bool) { w.preserveDevices = enabled }

// SetPreserveLinks controls whether symlink targets are written.
func (w *FlistWriter) SetPreserveLinks(enabled bool) { w.preserveLinks = enabled }

// SetPreserveHardlinks controls whether hard link fields are written.
func (w *FlistWriter) SetPreserveHardlinks(enabled bool) { w.preserveHardlinks = enabled }

// SetAlwaysChecksum controls whether checksum fields are written.
func (w *FlistWriter) SetAlwaysChecksum(enabled bool) { w.alwaysChecksum = enabled }

// SetChecksumDigest names the digest of the always_checksum values, which is the negotiated one of [SupportedChecksums].  It only needs saying when that is not md4 or md5, whose lengths are the same.
func (w *FlistWriter) SetChecksumDigest(digest string) { w.checksumDigest = digest }

// WriteEntry writes a file list entry, matching upstream send_file_entry() field order and delta-encoding rules.
//
// Hard links are written from the link count, device, and inode.  Below protocol 30 the device and inode go on the wire.  From there on the first entry written of a file with several links leads a group, and each later one is sent as just its name and a reference to the first, whose other fields stand for its own.  The [FlistEntry.Hlinked] and [FlistEntry.HlinkNdx] which a reader reports are not consulted.
func (w *FlistWriter) WriteEntry(e *FlistEntry) error {
	grouped := w.version >= 30 && w.preserveHardlinks && e.Mode&0o170000 != 0o040000 && e.Nlink > 1
	var (
		id     = hlinkID{e.Dev, e.Ino}
		head   hlinkHead
		linked bool // an earlier entry leads the group of this one
	)
	if grouped {
		if head, linked = w.hlinkHeads[id]; linked {
			first := head.entry
			first.Name = e.Name
			e = &first
		}
	}
	xflags := w.computeXflags(e)
	if grouped {
		xflags |= XmitHlinked
		if !linked {
			xflags |= XmitHlinkFirst
		}
	}

	// write xflags, which may come out with a bit which only keeps the byte from being zero, and which the name which follows has to be written to match
	xflags, err := writeXflags(w.w, xflags, e.Mode, w.version, w.varintFlistFlags)
	if err != nil {
		return err
	}

	// name: prefix match + suffix
	l1 := commonPrefixLen(w.lastName, e.Name)
	l2 := len(e.Name) - l1

	if xflags&XmitSameName != 0 {
		if err := writeByte(w.w, byte(l1)); err != nil {
			return err
		}
	}
	if xflags&XmitLongName != 0 {
		if err := writeVarint30(w.w, w.version, int32(l2)); err != nil {
			return err
		}
	} else {
		if err := writeByte(w.w, byte(l2)); err != nil {
			return err
		}
	}
	if l2 > 0 {
		if _, err := w.w.Write([]byte(e.Name[l1:])); err != nil {
			return err
		}
	}
	w.lastName = e.Name
	if linked {
		return w.writeHlinkReference(&head)
	}

	// file size: longint below proto 30, varlong30 from there on
	if w.version < 30 {
		if err := WriteLongInt(w.w, e.Size); err != nil {
			return err
		}
	} else {
		if err := WriteVarlong(w.w, e.Size, 3); err != nil {
			return err
		}
	}

	// mtime
	if xflags&XmitSameTime == 0 {
		if w.version >= 30 {
			if err := WriteVarlong(w.w, e.Mtime, 4); err != nil {
				return err
			}
		} else {
			if err := WriteUint32(w.w, uint32(e.Mtime)); err != nil {
				return err
			}
		}
		w.lastMtime = e.Mtime
	}

	// mod_nsec (proto >= 31)
	if xflags&XmitModNsec != 0 {
		if err := WriteVarint(w.w, e.ModNsec); err != nil {
			return err
		}
	}

	// mode
	if xflags&XmitSameMode == 0 {
		if err := WriteUint32(w.w, e.Mode); err != nil {
			return err
		}
		w.lastMode = e.Mode
	}

	// atime
	if w.hasAtimes && (e.Mode&0o170000) != 0o040000 && xflags&XmitSameAtime == 0 {
		if err := WriteVarlong(w.w, e.Atime, 4); err != nil {
			return err
		}
		w.lastAtime = e.Atime
	}

	// uid
	if w.preserveUID && xflags&XmitSameUID == 0 {
		if w.version >= 30 {
			if err := WriteVarint(w.w, e.UID); err != nil {
				return err
			}
			if xflags&XmitUserNameFollows != 0 {
				if err := writeByte(w.w, byte(len(e.UserName))); err != nil {
					return err
				}
				if len(e.UserName) > 0 {
					if _, err := w.w.Write([]byte(e.UserName)); err != nil {
						return err
					}
				}
			}
		} else {
			if err := WriteUint32(w.w, uint32(e.UID)); err != nil {
				return err
			}
		}
		w.lastUID = e.UID
	}

	// gid
	if w.preserveGID && xflags&XmitSameGID == 0 {
		if w.version >= 30 {
			if err := WriteVarint(w.w, e.GID); err != nil {
				return err
			}
			if xflags&XmitGroupNameFollows != 0 {
				if err := writeByte(w.w, byte(len(e.GroupName))); err != nil {
					return err
				}
				if len(e.GroupName) > 0 {
					if _, err := w.w.Write([]byte(e.GroupName)); err != nil {
						return err
					}
				}
			}
		} else {
			if err := WriteUint32(w.w, uint32(e.GID)); err != nil {
				return err
			}
		}
		w.lastGID = e.GID
	}

	// device rdev
	hasRdev := carriesRdev(e.Mode, w.version, w.preserveDevices, w.preserveSpecials)
	if hasRdev {
		if w.version < 28 {
			// the full packed dev_t as a single int32
			if xflags&XmitSameRdevPre28 == 0 {
				if err := WriteUint32(w.w, packRdev(e.RdevMajor, e.RdevMinor)); err != nil {
					return err
				}
			}
		} else if w.version < 30 {
			if xflags&XmitSameRdevMajor == 0 {
				if err := WriteUint32(w.w, e.RdevMajor); err != nil {
					return err
				}
				w.lastRdevMajor = e.RdevMajor
			}
			if xflags&XmitRdevMinor8Pre30 != 0 {
				if err := writeByte(w.w, byte(e.RdevMinor)); err != nil {
					return err
				}
			} else {
				if err := WriteUint32(w.w, e.RdevMinor); err != nil {
					return err
				}
			}
		} else {
			if xflags&XmitSameRdevMajor == 0 {
				if err := WriteVarint(w.w, int32(e.RdevMajor)); err != nil {
					return err
				}
				w.lastRdevMajor = e.RdevMajor
			}
			if err := WriteVarint(w.w, int32(e.RdevMinor)); err != nil {
				return err
			}
		}
	}

	// symlink target -- length is varint30: an int32 below proto 30, a varint from there on
	isSymlink := (e.Mode & 0o170000) == 0o120000
	if w.preserveLinks && isSymlink {
		varLen := int32(len(e.LinkTarget))
		if w.version < 30 {
			if err := WriteInt32(w.w, varLen); err != nil {
				return err
			}
		} else {
			if err := WriteVarint(w.w, varLen); err != nil {
				return err
			}
		}
		if len(e.LinkTarget) > 0 {
			if _, err := w.w.Write([]byte(e.LinkTarget)); err != nil {
				return err
			}
		}
	}

	// hard link dev/ino (proto < 30); below proto 28 every regular file carries the pair unconditionally (no flag byte); proto 28-29 carry it only for the flagged (multiple-link) entries, the flag being computed in computeXflags; Dev is written as given
	isReg := (e.Mode & 0o170000) == 0o100000
	hlink := w.version < 30 &&
		((w.version < 28 && w.preserveHardlinks && isReg) ||
			(w.version >= 28 && xflags&XmitHlinked != 0))
	if hlink {
		if w.version < 26 {
			if err := WriteUint32(w.w, uint32(e.Dev)); err != nil {
				return err
			}
			if err := WriteUint32(w.w, uint32(e.Ino)); err != nil {
				return err
			}
		} else {
			if xflags&XmitSameDevPre30 == 0 {
				if err := WriteLongInt(w.w, e.Dev); err != nil {
					return err
				}
			}
			if err := WriteLongInt(w.w, e.Ino); err != nil {
				return err
			}
		}
	}

	// checksum (always_checksum) -- proto < 28 sent a (null) checksum for every entry, not just regular files
	if w.alwaysChecksum && ((e.Mode&0o170000) == 0o100000 || w.version < 28) {
		n := flistChecksumLen(w.version, w.checksumDigest)
		csum := e.Checksum
		if len(csum) == 0 {
			csum = make([]byte, n)
		}
		if len(csum) != n {
			return fmt.Errorf("checksum of %s is %d bytes, not %d", e.Name, len(csum), n)
		}
		if _, err := w.w.Write(csum); err != nil {
			return err
		}
	}

	if grouped {
		if w.hlinkHeads == nil {
			w.hlinkHeads = make(map[hlinkID]hlinkHead)
		}
		w.hlinkHeads[id] = hlinkHead{ndx: w.used, entry: *e}
	}
	w.used++
	return nil
}

// SetID0Names enables the id-0 name extension (CF_ID0_NAMES negotiated):
// each id list terminator carries an (empty) name for id 0.
func (w *FlistWriter) SetID0Names(enabled bool) { w.id0Names = enabled }

// WriteIDLists writes the uid/gid name lists that follow the end marker when uid/gid preservation is on (upstream send_id_lists).  This writer never resolves names, so each preserved id space contributes only its terminator:
// a zero id (int32 for proto < 30, varint for proto >= 30) followed by an empty name when [FlistWriter.SetID0Names] is enabled.
func (w *FlistWriter) WriteIDLists() error {
	for _, preserve := range [2]bool{w.preserveUID, w.preserveGID} {
		if !preserve {
			continue
		}
		if w.version >= 30 {
			if err := WriteVarint(w.w, 0); err != nil {
				return err
			}
		} else {
			if err := WriteInt32(w.w, 0); err != nil {
				return err
			}
		}
		if w.id0Names {
			if err := writeByte(w.w, 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteIOErrorTrailer writes the int32 io_error value that terminates the file list for proto < 30 (upstream send_file_list).  For proto >= 30 the io_error travels as an MSG_IO_ERROR message and the trailer is a no-op.
func (w *FlistWriter) WriteIOErrorTrailer(ioError int) error {
	if w.version >= 30 {
		return nil
	}
	return WriteInt32(w.w, int32(ioError))
}

// SetSafeFlist records that CF_SAFE_FLIST was negotiated, which lets a file list without varint flags carry I/O errors in its end marker (as protocol 31 and later always may).
func (w *FlistWriter) SetSafeFlist(enabled bool) { w.safeFlist = enabled }

// WriteEndMarker writes the end-of-list marker, carrying the sender's I/O error bits where this protocol's marker can (upstream write_end_of_flist).  Elsewhere they travel separately: in the [FlistWriter.WriteIOErrorTrailer] below proto 30, and in a MSG_IO_ERROR message from proto 30 without a safe file list.
func (w *FlistWriter) WriteEndMarker(ioError int) error {
	if w.varintFlistFlags {
		if err := WriteVarint(w.w, 0); err != nil {
			return err
		}
		return WriteVarint(w.w, int32(ioError))
	}
	if ioError != 0 && w.version >= 30 && (w.safeFlist || w.version >= 31) {
		if err := WriteUint16(w.w, XmitExtendedFlags|XmitIoErrorEndlist); err != nil {
			return err
		}
		return WriteVarint(w.w, int32(ioError))
	}
	return writeByte(w.w, 0)
}

// computeXflags calculates the delta-encoding xmit flags for a file entry, mirroring upstream send_file_entry() flag construction.
func (w *FlistWriter) computeXflags(e *FlistEntry) int {
	xflags := 0
	lastName := w.lastName
	isDir := (e.Mode & 0o170000) == 0o040000

	// the base flag of a directory (upstream send_file_entry):
	// proto >= 30 content dirs carry only the TOP_DIR bit when they are the root; non-content dirs carry NO_CONTENT_DIR (or both, for an implied parent); below proto 30 only TOP_DIR exists
	if isDir {
		if w.version >= 30 && e.NoContentDir {
			xflags |= XmitNoContentDir
			if e.TopDir {
				xflags |= XmitTopDir
			}
		} else if e.TopDir {
			xflags |= XmitTopDir
		}
	}

	if e.Mode == w.lastMode {
		xflags |= XmitSameMode
	}
	// uid/gid: the SAME flag is set whenever the field is not preserved at all, or the value matches the previous entry (which must exist)
	if !w.preserveUID || (lastName != "" && e.UID == w.lastUID) {
		xflags |= XmitSameUID
	}
	if !w.preserveGID || (lastName != "" && e.GID == w.lastGID) {
		xflags |= XmitSameGID
	}
	if e.Mtime == w.lastMtime {
		xflags |= XmitSameTime
	}

	// name prefix matching
	l1 := commonPrefixLen(lastName, e.Name)
	l2 := len(e.Name) - l1
	if l1 > 0 {
		xflags |= XmitSameName
	}
	if l2 > 255 {
		xflags |= XmitLongName
	}

	// mod_nsec -- only exists in proto 31 and later
	if w.version >= 31 && e.ModNsec != 0 {
		xflags |= XmitModNsec
	}

	// atime -- only when atimes are tracked and entry is not a directory
	if w.hasAtimes && !isDir && e.Atime == w.lastAtime {
		xflags |= XmitSameAtime
	}

	// hard link flag (proto 28-29): carried by the multiple-link non-directory entries; the dev number is omitted when it repeats the previous one (upstream XMIT_SAME_DEV_pre30)
	if w.version >= 28 && w.version < 30 && w.preserveHardlinks && !isDir && e.Nlink > 1 {
		if e.Dev == w.lastDev {
			xflags |= XmitSameDevPre30
		} else {
			w.lastDev = e.Dev
		}
		xflags |= XmitHlinked
	}

	return xflags
}

// writeXflags encodes the xflags value according to the protocol version, and returns the value as it went out: upstream (flist.c send_file_entry) keeps one variable for it, so a flag which is only there to keep the first byte from being zero also decides how the name is written.
func writeXflags(w io.Writer, xflags int, mode uint32, version int, varintFlistFlags bool) (int, error) {
	if varintFlistFlags {
		// proto-32 compat: varint encoding, zero sent as sentinel
		if xflags == 0 {
			xflags = XmitExtendedFlags
		}
		return xflags, WriteVarint(w, int32(xflags))
	}

	if version >= 28 {
		// avoid sending zero (signals end-of-list)
		isDir := (mode & 0o170000) == 0o040000
		if xflags == 0 && !isDir {
			xflags |= XmitTopDir
		}
		if (xflags&0xFF00 != 0) || xflags == 0 {
			xflags |= XmitExtendedFlags
			return xflags, WriteUint16(w, uint16(xflags))
		}
		return xflags, writeByte(w, byte(xflags))
	}

	// proto < 28: single byte, avoid zero
	isDir := (mode & 0o170000) == 0o040000
	if xflags == 0 {
		if isDir {
			xflags = XmitLongName
		} else {
			xflags = XmitTopDir
		}
	}
	return xflags, writeByte(w, byte(xflags))
}
