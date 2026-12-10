//go:build unix

package cridial

import (
	"strings"

	"google.golang.org/grpc"
)

// Target returns the gRPC target and dial options for a CRI endpoint given
// as a socket path, with or without the unix:// scheme.
func Target(endpoint string) (string, []grpc.DialOption) {
	return "unix://" + strings.TrimPrefix(endpoint, "unix://"), nil
}
