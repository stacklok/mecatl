package sessiondebug

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	"github.com/stacklok/mecatl/engine/kernel/session"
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

// --- Package-internal caller surface ---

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
	return summaryfmt.QuoteBounded(s, r.MaxTextBytes)
}

// jsonOrQuote renders raw as compact single-line JSON when it is valid JSON,
// contains only printable UTF-8 runes, and fits within MaxTextBytes (when
// positive). Otherwise it falls back to quote so non-JSON, control characters,
// and truncated values stay single-line and bounded.
func (r Renderer) jsonOrQuote(raw []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		compact := buf.String()
		if isPrintableSingleLine(compact) {
			if r.MaxTextBytes > 0 && len(compact) > r.MaxTextBytes {
				return r.quote(compact)
			}
			return compact
		}
	}
	return r.quote(string(raw))
}

// shortScopedID strips the leading "<session>:" prefix from a scoped session
// occurrence ID ("<session>:run:1:req:2" -> "run:1:req:2"), leaving non-scoped
// or empty strings unchanged.
func shortScopedID(s string) string {
	if _, rest, ok := strings.Cut(s, ":"); ok {
		return rest
	}
	return s
}

// writeShortRunRequest appends shortened non-zero run/request IDs, omitting run
// when request already carries the same run prefix.
func writeShortRunRequest(w *summaryfmt.Writer, runID session.RunID, reqID session.ModelRequestID) {
	if req := shortScopedID(reqID.String()); req != "" {
		if run := shortScopedID(runID.String()); run != "" && !runID.Equal(reqID.RunID()) {
			w.Field("run", run)
		}
		w.Field("request", req)
		return
	}
	if run := shortScopedID(runID.String()); run != "" {
		w.Field("run", run)
	}
}

// --- File-private helpers ---

func isPrintableSingleLine(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, ru := range s {
		if !unicode.IsPrint(ru) {
			return false
		}
	}
	return true
}
