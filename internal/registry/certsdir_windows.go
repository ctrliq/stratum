package registry

import "strings"

// hostDirName is the certs.d directory containerd reads for host on Windows,
// where a directory name cannot hold the colon before a port: containerd
// looks for host_port_ first.
func hostDirName(host string) string {
	if i := strings.LastIndex(host, ":"); i > 0 {
		return host[:i] + "_" + host[i+1:] + "_"
	}
	return host
}
