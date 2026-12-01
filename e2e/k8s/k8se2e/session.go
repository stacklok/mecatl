//go:build kind_e2e

package k8se2e

// The users the suites' Dex instances sign in, and their shared password.
const (
	DexPass    = "password"
	AliceEmail = "alice@example.com"
	BobEmail   = "bob@example.com"
)

// DefaultSessionCreateBody omits the mode so the session starts in the
// deployment's default permission mode (the Kind values select yolo).
func DefaultSessionCreateBody() []byte {
	return []byte(`{}`)
}
