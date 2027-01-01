//go:build !linux

package credentialbackend

// MaybeRunHelper is a no-op: only Linux auto selection probes Secret Service.
func MaybeRunHelper([]string) {}
