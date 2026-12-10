//go:build windows

package atomicfile

// fsyncDir does nothing: Windows cannot flush a directory handle, and NTFS
// journals the rename that put the entry there.
func fsyncDir(string) error { return nil }
