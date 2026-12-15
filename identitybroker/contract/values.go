package contract

import (
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxScheduleGrantMaxLifetime bounds a schedule grant's maximum lifetime,
// identitybroker.Limits.ScheduleGrantMaxLifetime: ToolHive's largest
// refresh_token_max_lifetime. A caller that knows no authorization server
// maximum asks for a horizon this far ahead, which the server caps at its own.
const MaxScheduleGrantMaxLifetime = 720 * time.Hour

// MaxToolCallIDBytes bounds a tool call ID the broker records, so every
// recorded ID can be followed.
const MaxToolCallIDBytes = 256

// ValidToolCallID reports whether id can be recorded as a transcript point:
// non-empty, valid UTF-8, printable text without spaces, at most
// MaxToolCallIDBytes long. mecak8s sends no ID it fails, and the decision then
// marks the point unavailable.
//
// This is a deliberate second copy of session.ValidToolCallID, which the
// transcript read and mecak8s use. The contract imports no Mecatl package,
// so the broker can become its own service, and it keeps the rule here
// rather than import it. It does not share IsToken with the broker's other
// fields, so changing those rules leaves this one alone;
// TestTheBrokerRecordsTheToolCallIDsATranscriptReadFollows, in the root
// module's internal/identitybrokerintegration, pins both copies to the same
// accepted IDs.
func ValidToolCallID(id string) bool {
	if id == "" || len(id) > MaxToolCallIDBytes || !utf8.ValidString(id) {
		return false
	}
	for _, r := range id {
		if r == ' ' || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// IsToken reports whether s is a non-empty, valid UTF-8 string of printable,
// non-space characters. Every identifier a request names follows it, as do
// definition revisions, provenance profiles, and metadata keys, and the
// broker applies it to its own configuration. They are opaque to the broker
// but must be unambiguous when compared or recorded, so
// whitespace, control characters, and invisible format characters such as
// zero-width spaces and direction overrides are rejected.
func IsToken(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == ' ' || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
