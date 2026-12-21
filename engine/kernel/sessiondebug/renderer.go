package sessiondebug

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Renderer renders session values as payload-bearing diagnostic text; see the
// package documentation for when that is appropriate. Methods are pure,
// deterministic and safe for concurrent use. The zero Renderer is valid and
// renders text untruncated.
type Renderer struct {
	// MaxTextBytes bounds each rendered text, argument, output or error payload
	// to this many bytes of source text. A longer payload is cut on a UTF-8 rune
	// boundary and followed by "..." outside its quotes. Zero and negative values
	// render payloads untruncated. Metadata labels are bounded independently by
	// the Summary methods.
	MaxTextBytes int
}

// lines accumulates a header followed by indented payload lines.
type lines struct{ b strings.Builder }

func (l *lines) write(s string)   { _, _ = l.b.WriteString(s) }
func (l *lines) writeByte(c byte) { _ = l.b.WriteByte(c) }
func (l *lines) len() int         { return l.b.Len() }
func (l *lines) String() string   { return l.b.String() }

// add appends a newline, depth two-space indents, then parts concatenated.
func (l *lines) add(depth int, parts ...string) {
	l.writeByte('\n')
	for range depth {
		l.write("  ")
	}
	for _, p := range parts {
		l.write(p)
	}
}

// indent prefixes every line of s with two spaces.
func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}

// quote renders s as a Go-quoted literal, escaping newlines and other
// non-printable runes so one payload stays on one line, after applying
// MaxTextBytes.
func (r Renderer) quote(s string) string {
	cut := r.MaxTextBytes > 0 && len(s) > r.MaxTextBytes
	if cut {
		n := r.MaxTextBytes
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
