package summaryfmt

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxLabelBytes bounds each free-form metadata label written by Summary methods
// so diagnostic output does not grow with payload size.
const MaxLabelBytes = 64

// QuoteBounded returns s as a Go-quoted single-line string literal after cutting
// it to maxBytes source bytes on a UTF-8 rune boundary when maxBytes > 0 and
// len(s) > maxBytes. A cut string gains a trailing "..." outside its quotes.
// Zero and negative maxBytes render s untruncated.
//
// Because strconv.Quote escapes newlines, carriage returns, and every other
// non-printable rune, the result never spans lines.
func QuoteBounded(s string, maxBytes int) string {
	cut := maxBytes > 0 && len(s) > maxBytes
	if cut {
		n := maxBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	q := strconv.Quote(s)
	if cut {
		q += "..."
	}
	return q
}

// Writer builds one-line "key=value" diagnostic summaries. Free-form labels are
// always written through QuoteBounded(..., MaxLabelBytes), so output never spans
// lines or grows with payload size.
type Writer struct {
	b strings.Builder
}

// Write appends s verbatim.
func (w *Writer) Write(s string) { _, _ = w.b.WriteString(s) }

// Byte appends c verbatim.
func (w *Writer) Byte(c byte) { _ = w.b.WriteByte(c) }

// String returns the accumulated summary text.
func (w *Writer) String() string { return w.b.String() }

// Field appends " key=value" with value written verbatim. Callers pass only
// trusted closed-vocabulary values, validated IDs, or formatted numbers.
func (w *Writer) Field(key, value string) {
	w.Byte(' ')
	w.Write(key)
	w.Byte('=')
	w.Write(value)
}

// Count appends " key=n".
func (w *Writer) Count(key string, n int) { w.Field(key, strconv.Itoa(n)) }

// Int64 appends " key=n".
func (w *Writer) Int64(key string, n int64) { w.Field(key, strconv.FormatInt(n, 10)) }

// Label appends " key=<quoted bounded value>".
func (w *Writer) Label(key, value string) {
	w.Byte(' ')
	w.Write(key)
	w.Byte('=')
	w.Quoted(value)
}

// Quoted appends QuoteBounded(value, MaxLabelBytes).
func (w *Writer) Quoted(value string) { w.Write(QuoteBounded(value, MaxLabelBytes)) }

// Token appends " key=value" verbatim when value is a short safe ASCII token
// (such as a closed-vocabulary value or Enum(n)), and otherwise falls back to
// Label so unexpected values cannot break the line.
func (w *Writer) Token(key, value string) {
	if isSimpleToken(value) {
		w.Field(key, value)
		return
	}
	w.Label(key, value)
}

// --- File-private helpers ---

func isSimpleToken(s string) bool {
	if len(s) == 0 || len(s) > MaxLabelBytes {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '(' || c == ')'
		if !ok {
			return false
		}
	}
	return true
}
