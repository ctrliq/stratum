//go:build unix

package fileowner

import (
	"os"
	"syscall"
)

// UID returns the uid that owns the file fi describes. ok is false when fi
// carries no owner.
func UID(fi os.FileInfo) (uid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}
