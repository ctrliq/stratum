package registry

import "strings"

// hostDirName is the certs.d directory containerd reads for host on Windows,
// where a directory name cannot hold a colon: containerd looks for
// host_port_ first, with the colons an IPv6 address has left out.
func hostDirName(host string) string {
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.HasSuffix(host, "]") {
		host = host[:i] + "_" + host[i+1:] + "_"
	}
	return strings.ReplaceAll(host, ":", "")
}
