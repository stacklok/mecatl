package session

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Summary bounds. A summary is diagnostic text: every free-form label is cut to
// maxSummaryLabelBytes and every repeated element list to maxSummaryListed
// entries, so summary size does not grow with payload size.
const (
	maxSummaryLabelBytes = 64
	maxSummaryListed     = 8
)

// summaryWriter builds one-line "key=value" summaries. Free-form labels are
// always written through strconv.Quote, which escapes newlines, carriage returns
// and every other non-printable rune, so output never spans lines. Closed
// vocabulary values (kinds, reasons, classes) are validated on decode and are
// written unquoted.
type summaryWriter struct{ b strings.Builder }

func (w *summaryWriter) write(s string)   { _, _ = w.b.WriteString(s) }
func (w *summaryWriter) writeByte(c byte) { _ = w.b.WriteByte(c) }
func (w *summaryWriter) String() string   { return w.b.String() }

// field appends " key=value" with value written verbatim.
func (w *summaryWriter) field(key, value string) {
	w.writeByte(' ')
	w.write(key)
	w.writeByte('=')
	w.write(value)
}

// count appends " key=n".
func (w *summaryWriter) count(key string, n int) { w.field(key, strconv.Itoa(n)) }

// label appends " key=<quoted bounded value>".
func (w *summaryWriter) label(key, value string) {
	w.writeByte(' ')
	w.write(key)
	w.writeByte('=')
	w.quoted(value)
}

// quoted writes a quoted label cut to maxSummaryLabelBytes on a rune boundary,
// with a trailing "..." outside the quotes when cut.
func (w *summaryWriter) quoted(value string) {
	cut := len(value) > maxSummaryLabelBytes
	if cut {
		n := maxSummaryLabelBytes
		for n > 0 && !utf8.RuneStart(value[n]) {
			n--
		}
		value = value[:n]
	}
	w.write(strconv.Quote(value))
	if cut {
		w.write("...")
	}
}

// names appends " key=[\"a\" \"b\" +N]" for n names produced by at, listing at
// most maxSummaryListed.
func (w *summaryWriter) names(key string, n int, at func(int) string) {
	w.writeByte(' ')
	w.write(key)
	w.write("=[")
	for i := 0; i < n && i < maxSummaryListed; i++ {
		if i > 0 {
			w.writeByte(' ')
		}
		w.quoted(at(i))
	}
	if n > maxSummaryListed {
		w.write(" +")
		w.write(strconv.Itoa(n - maxSummaryListed))
	}
	w.writeByte(']')
}
