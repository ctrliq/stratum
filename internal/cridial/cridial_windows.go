package cridial

import (
	"context"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
	"google.golang.org/grpc"
)

// Target returns the gRPC target and dial options for a CRI endpoint given
// as a named pipe, either \\.\pipe\name or npipe:////./pipe/name. gRPC has
// no resolver for pipes, so the target passes through to a pipe dialer.
func Target(endpoint string) (string, []grpc.DialOption) {
	pipe := pipePath(endpoint)
	return "passthrough:///" + pipe, []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return winio.DialPipeContext(ctx, pipe)
		}),
	}
}

func pipePath(endpoint string) string {
	return strings.ReplaceAll(strings.TrimPrefix(endpoint, "npipe://"), "/", `\`)
}
