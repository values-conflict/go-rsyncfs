package rsyncfs

import (
	"fmt"
	"io"
	"io/fs"

	"github.com/values-conflict/go-rsyncfs/protocol"
)

// countingConn tracks the traffic on a connection for the statistics exchange (upstream stats.total_read and stats.total_written), and the first failure of the transport, which is the end of any conversation with the peer.
type countingConn struct {
	rw            io.ReadWriter
	read, written int64
	failed        error
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.rw.Read(p)
	c.read += int64(n)
	if err != nil && c.failed == nil {
		c.failed = err
	}
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.rw.Write(p)
	c.written += int64(n)
	if err != nil && c.failed == nil {
		c.failed = err
	}
	return n, err
}

// sendStats writes the daemon's transfer statistics (upstream handle_stats for am_daemon && am_sender): the bytes read, bytes written, and total file size, plus the file list build and transfer times (which are not measured here) from proto 29.  The values are varlong30 from proto 30 on and longint before.
func (st *transferState) sendStats() error {
	totalSize := int64(0)
	for _, e := range st.entries {
		if e.mode.IsRegular() || e.mode.Type() == fs.ModeSymlink {
			totalSize += e.size
		}
	}
	vals := []int64{st.traffic.read, st.traffic.written, totalSize}
	if st.ver >= 29 {
		vals = append(vals, 0, 0) // flist_buildtime, flist_xfertime
	}
	for _, v := range vals {
		if st.ver >= 30 {
			if err := protocol.WriteVarlong(st.out, v, 3); err != nil {
				return fmt.Errorf("write stat: %w", err)
			}
		} else {
			if err := protocol.WriteLongInt(st.out, v); err != nil {
				return fmt.Errorf("write stat: %w", err)
			}
		}
	}
	return st.flush()
}
