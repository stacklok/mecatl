package modeldisplay_test

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
)

func TestQualifiedID(t *testing.T) {
	cases := []struct {
		name, provider, model, want string
	}{
		{"provider and model", "openai", "gpt-5", "openai/gpt-5"},
		{"nested slash in model", "openrouter", "anthropic/claude-sonnet-4", "openrouter/anthropic/claude-sonnet-4"},
		{"model only", "", "gpt-5", "gpt-5"},
		{"provider only", "openai", "", "openai"},
		{"neither", "", "", ""},
		{"sanitizes control bytes", "openai\x1b\a", "gpt-5\n\t", "openai/gpt-5"},
		{"control-wrapped whitespace canonicalized before trim", "\x1b \x07", "gpt-5", "gpt-5"},
		{"control-only inputs become empty", "\x1b\a", "\n\t", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := modeldisplay.QualifiedID(tc.provider, tc.model); got != tc.want {
				t.Fatalf("QualifiedID(%q, %q) = %q, want %q", tc.provider, tc.model, got, tc.want)
			}
		})
	}
}

func TestEffortLabel(t *testing.T) {
	cases := []struct {
		name, applied, requested, want string
	}{
		{"unset maps to auto", "", "", "auto"},
		{"explicit auto maps to auto", "auto", "", "auto"},
		{"requested auto maps to auto", "", "auto", "auto"},
		{"active concrete tier", "high", "", "high"},
		{"matching requested and applied", "high", "high", "high"},
		{"stepped down to lower tier", "high", "xhigh", "xhigh→high"},
		{"stepped down to auto", "", "xhigh", "xhigh→auto"},
		{"stepped down from requested to explicit auto", "auto", "max", "max→auto"},
		{"sanitizes controls", "high\x1b\a", "xhigh\n\t", "xhigh→high"},
		{"control-wrapped auto normalizes cleanly", "\x1b auto \x07", "\x1b auto \x07", "auto"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := modeldisplay.EffortLabel(tc.applied, tc.requested); got != tc.want {
				t.Fatalf("EffortLabel(%q, %q) = %q, want %q", tc.applied, tc.requested, got, tc.want)
			}
		})
	}
}

func TestTuple(t *testing.T) {
	if got, want := modeldisplay.Tuple("openai", "gpt-5", "high", ""), "openai/gpt-5 (high)"; got != want {
		t.Fatalf("Tuple active = %q, want %q", got, want)
	}
	if got, want := modeldisplay.Tuple("openai", "gpt-5", "", ""), "openai/gpt-5 (auto)"; got != want {
		t.Fatalf("Tuple auto = %q, want %q", got, want)
	}
	if got, want := modeldisplay.Tuple("openai", "gpt-5", "high", "xhigh"), "openai/gpt-5 (xhigh→high)"; got != want {
		t.Fatalf("Tuple stepped down = %q, want %q", got, want)
	}
	if got, want := modeldisplay.Tuple("openai", "gpt-5", "", "xhigh"), "openai/gpt-5 (xhigh→auto)"; got != want {
		t.Fatalf("Tuple stepped down to auto = %q, want %q", got, want)
	}
	if got, want := modeldisplay.Tuple("", "gpt-5", "medium", ""), "gpt-5 (medium)"; got != want {
		t.Fatalf("Tuple model only = %q, want %q", got, want)
	}
	if got := modeldisplay.Tuple("", "", "high", ""); got != "" {
		t.Fatalf("Tuple empty identity = %q, want empty", got)
	}
}

func TestElideTuplePreservesEffortWhenRoomPermits(t *testing.T) {
	// Long provider/model with stepped-down effort constrained to 32 cells.
	got := modeldisplay.ElideTuple("openrouter", "anthropic/claude-sonnet-4-5", "high", "xhigh", 32)
	if w := ansi.StringWidth(got); w > 32 {
		t.Fatalf("width(%q) = %d, want <= 32", got, w)
	}
	if !strings.HasSuffix(got, " (xhigh→high)") {
		t.Fatalf("ElideTuple = %q, want preserved suffix %q", got, " (xhigh→high)")
	}

	// Non-positive widths return empty string.
	for _, maxW := range []int{-5, 0} {
		if s := modeldisplay.ElideTuple("openai", "gpt-5", "high", "", maxW); s != "" {
			t.Fatalf("maxW=%d: got %q, want empty", maxW, s)
		}
	}

	// Minimum width preserving suffix (" (xhigh→high)" is 13 cells, + 2 = 15).
	atMin := modeldisplay.ElideTuple("openrouter", "anthropic/claude-sonnet-4-5", "high", "xhigh", 15)
	if !strings.HasSuffix(atMin, " (xhigh→high)") || ansi.StringWidth(atMin) > 15 {
		t.Fatalf("maxW=15: got %q (width %d), want preserved suffix within 15", atMin, ansi.StringWidth(atMin))
	}

	// Extremely narrow positive widths degrade cleanly, staying non-empty and within maxWidth.
	for _, maxW := range []int{1, 2, 5, 10, 14, 20} {
		s := modeldisplay.ElideTuple("openrouter", "anthropic/claude-sonnet-4-5", "high", "xhigh", maxW)
		if s == "" {
			t.Fatalf("maxW=%d: got empty string, want non-empty truncated output", maxW)
		}
		if w := ansi.StringWidth(s); w > maxW {
			t.Fatalf("maxW=%d: width(%q) = %d, exceeds limit", maxW, s, w)
		}
	}

	// Wide-character model names respect cell width and preserve suffix.
	wide := modeldisplay.ElideTuple("prov", "界界界界界界界界界界", "high", "", 16)
	if w := ansi.StringWidth(wide); w > 16 || !strings.HasSuffix(wide, " (high)") {
		t.Fatalf("wide = %q (width %d), want width <= 16 and suffix (high)", wide, w)
	}
}

func TestMinTupleWidthMatchesElideTuple(t *testing.T) {
	minW := modeldisplay.MinTupleWidth("high", "xhigh")
	// " (xhigh→high)" is 13 cells, plus the 2-cell minimal model prefix.
	if minW != 15 {
		t.Fatalf("MinTupleWidth = %d, want 15", minW)
	}
	atMin := modeldisplay.ElideTuple("openrouter", "anthropic/claude-sonnet-4-5", "high", "xhigh", minW)
	if !strings.HasSuffix(atMin, " (xhigh→high)") || ansi.StringWidth(atMin) > minW {
		t.Fatalf("ElideTuple at MinTupleWidth = %q, want intact suffix within %d", atMin, minW)
	}
	below := modeldisplay.ElideTuple("openrouter", "anthropic/claude-sonnet-4-5", "high", "xhigh", minW-1)
	if strings.HasSuffix(below, " (xhigh→high)") && ansi.StringWidth(below) > minW-1 {
		t.Fatalf("ElideTuple below MinTupleWidth overflowed: %q", below)
	}
}
