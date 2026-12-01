package client

import "google.golang.org/grpc/codes"

// IsContextWindowUnavailable reports a typed pre-execution admission rejection.
// Status text is deliberately not part of this classification.
func IsContextWindowUnavailable(err error) bool {
	return hasServerReason(err, codes.Unavailable, "context_window_unavailable")
}
