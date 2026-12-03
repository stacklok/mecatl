package supervisor

import (
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

// ServerKeepalive closes a connection, cancelling its calls, when a ping goes unanswered.
func ServerKeepalive(k kubernetes.ExecutorKeepalive) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: k.Interval, Timeout: k.Timeout}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime: kubernetes.ExecutorMinClientPing,
		}),
	}
}
