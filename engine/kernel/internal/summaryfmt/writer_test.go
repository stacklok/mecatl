package summaryfmt_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
)

func TestQuoteBounded(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"untruncated zero", "hello world", 0, `"hello world"`},
		{"untruncated negative", "hello world", -5, `"hello world"`},
		{"within limit", "hello", 10, `"hello"`},
		{"exact limit", "hello", 5, `"hello"`},
		{"ascii cut", "hello world", 5, `"hello"...`},
		{"escapes newlines", "a\nb\r\u2028c", 0, `"a\nb\r\u2028c"`},
		{"limit counts source bytes", "a\nbcd", 2, `"a\n"...`},
		{"rune boundary kept", "日本語", 3, `"日"...`},
		{"mid-rune backs up", "日本語", 4, `"日"...`},
		{"mid-rune two byte", "a" + strings.Repeat("é", 40), 64, `"a` + strings.Repeat("é", 31) + `"...`},
		{"limit smaller than first rune", "日本語", 2, `""...`},
		{"empty", "", 5, `""`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := summaryfmt.QuoteBounded(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("QuoteBounded(%q, %d) = %q; want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("invalid UTF-8: %q", got)
			}
			if strings.ContainsAny(got, "\n\r\u2028\u2029") {
				t.Fatalf("spans lines: %q", got)
			}
		})
	}
}

func TestWriter(t *testing.T) {
	var w summaryfmt.Writer
	w.Write("ev")
	w.Field("id", "run:1")
	w.Count("n", 3)
	w.Int64("big", 42)
	w.Label("name", "a\nb")
	w.Token("stage", "outcome-commit")
	w.Token("enum", "RunStage(99)")
	w.Token("empty", "")
	w.Token("bad", "bad\nval")
	w.Token("long", strings.Repeat("x", summaryfmt.MaxLabelBytes+1))
	want := `ev id=run:1 n=3 big=42 name="a\nb" stage=outcome-commit enum=RunStage(99) empty="" bad="bad\nval" long="` + strings.Repeat("x", summaryfmt.MaxLabelBytes) + `"...`
	if got := w.String(); got != want {
		t.Fatalf("Writer = %q\nwant   = %q", got, want)
	}
}
