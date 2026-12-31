package providerhttp

const (
	// SessionHeaderName is the canonical HTTP header carrying the active Session
	// identity as a non-authoritative routing and correlation hint. It mirrors
	// contracts/sessionaffinity.HeaderName (pinned by session_header_test.go;
	// internal/apicheck enforces byte-identical canonical validation vectors).
	SessionHeaderName = "X-Mecatl-Session-ID"
	// RootSessionHeaderName is the canonical HTTP header carrying the root
	// Session identity across delegated runs. It mirrors
	// contracts/sessionaffinity.RootHeaderName.
	RootSessionHeaderName = "X-Mecatl-Root-Session-ID"
	// MaxSessionHeaderBytes bounds the exact header value accepted for session
	// affinity headers. It mirrors contracts/sessionaffinity.MaxValueBytes.
	MaxSessionHeaderBytes = 256
)

// ValidSessionHeaderValue reports whether value can be carried unchanged by
// HTTP and gRPC as a session-affinity header value: 1..MaxSessionHeaderBytes
// printable ASCII bytes (0x20..0x7E) with no leading or trailing space. It
// deliberately performs no trimming, encoding, or other normalization, and
// mirrors contracts/sessionaffinity.ValidValue.
func ValidSessionHeaderValue(value string) bool {
	if value == "" || len(value) > MaxSessionHeaderBytes || value[0] == ' ' || value[len(value)-1] == ' ' {
		return false
	}
	for i := range len(value) {
		if value[i] < ' ' || value[i] > '~' {
			return false
		}
	}
	return true
}
