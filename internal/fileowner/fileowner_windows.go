//go:build windows

package fileowner

import "os"

// UID reports no owner: Windows files are owned by a SID, not a uid.
func UID(os.FileInfo) (uid uint32, ok bool) { return 0, false }
