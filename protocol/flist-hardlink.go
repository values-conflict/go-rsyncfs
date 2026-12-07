package protocol

import (
	"bytes"
	"fmt"
)

// firstIndex is the index of the first entry of the list being read.
func (r *FlistReader) firstIndex() int32 {
	if r.incRecurse {
		return 1
	}
	return 0
}

// readHlinkReference finishes an abbreviated hard link entry, whose only further field is the index of the first entry of its group: the rest is that entry's, and counts as the previous values for the entries which follow.
//
// Source: .upstream/flist.c, `if (first_hlink_ndx >= flist->ndx_start) {` in recv_file_entry.
func (r *FlistReader) readHlinkReference(entry *FlistEntry, xflags int) (*FlistEntry, error) {
	ref, err := ReadVarint(r.r)
	if err != nil {
		return nil, err
	}
	start, next := r.firstIndex(), entry.HlinkNdx
	if ref < 0 || ref >= next {
		return nil, fmt.Errorf("hard-link reference out of range: %d (%d)", ref, next)
	}
	// a lower index belongs to an earlier incremental list, and this reader has read none in which it could have been declared
	if ref < start {
		return nil, fmt.Errorf("hard-link gnum %d precedes flist start %d", ref, start)
	}
	// senders only ever refer to the first of a group, so only those are kept
	first, ok := r.hlinkHeads[ref]
	if !ok {
		return nil, fmt.Errorf("hard-link reference %d is not the first of a group", ref)
	}

	first.Name, first.HlinkNdx = entry.Name, ref
	first.Checksum = bytes.Clone(first.Checksum)
	*entry = first
	if err := checkRoot(entry); err != nil {
		return nil, err
	}
	r.lastMode, r.lastMtime = entry.Mode, entry.Mtime
	if r.hasAtimes && entry.Mode&0o170000 != 0o040000 {
		r.lastAtime = entry.Atime
	}
	if r.preserveUID {
		r.lastUID = entry.UID
	}
	if r.preserveGID {
		r.lastGID = entry.GID
	}
	if r.preserveDevices && carriesRdev(entry.Mode, r.version, true, false) {
		r.lastRdevMajor = entry.RdevMajor
	}
	r.used++
	return entry, nil
}

// hlinkID is how a filesystem says which names are the same file.
type hlinkID struct{ dev, ino int64 }

// hlinkHead is the first entry written of a hard link group, and its index.
type hlinkHead struct {
	ndx   int32
	entry FlistEntry
}

// writeHlinkReference finishes an abbreviated hard link entry with the index of the first entry of its group.  The reader takes the rest of the fields from that entry, so they are what the next one is compared with.
//
// Source: .upstream/flist.c, `if (first_hlink_ndx >= first_ndx)` in send_file_entry.
func (w *FlistWriter) writeHlinkReference(head *hlinkHead) error {
	if err := WriteVarint(w.w, head.ndx); err != nil {
		return err
	}
	entry := &head.entry
	w.lastMode, w.lastMtime = entry.Mode, entry.Mtime
	if w.hasAtimes && entry.Mode&0o170000 != 0o040000 {
		w.lastAtime = entry.Atime
	}
	if w.preserveUID {
		w.lastUID = entry.UID
	}
	if w.preserveGID {
		w.lastGID = entry.GID
	}
	w.used++
	return nil
}
