//go:build !windows

package registry

func hostDirName(host string) string { return host }
