package session

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/history/format"
)

// Decoding rejects unknown kinds, so only a hand-built view can reach the
// fallback; it must stay one bounded line.
func TestRecordViewSummaryUnknownKind(t *testing.T) {
	for name, tc := range map[string]struct{ kind, want string }{
		"plain":   {"future.kind", `record(unknown kind="future.kind")`},
		"newline": {"x\ny\r", `record(unknown kind="x\ny\r")`},
		"long":    {strings.Repeat("k", 100), `record(unknown kind="` + strings.Repeat("k", 64) + `"...)`},
		// Byte 64 lands inside a 2-byte rune, so the cut backs off to byte 63.
		"mid-rune": {"a" + strings.Repeat("é", 40), `record(unknown kind="a` + strings.Repeat("é", 31) + `"...)`},
	} {
		t.Run(name, func(t *testing.T) {
			v := RecordView{record: &materializedRecord{value: format.Record{Kind: tc.kind}}}
			got := v.Summary()
			if got != tc.want {
				t.Fatalf("Summary = %q; want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("summary is not valid UTF-8: %q", got)
			}
		})
	}
}
