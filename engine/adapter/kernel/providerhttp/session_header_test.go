package providerhttp_test

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
)

func TestSessionHeaderConstants(t *testing.T) {
	if providerhttp.SessionHeaderName != "X-Mecatl-Session-ID" {
		t.Fatalf("SessionHeaderName = %q", providerhttp.SessionHeaderName)
	}
	if providerhttp.RootSessionHeaderName != "X-Mecatl-Root-Session-ID" {
		t.Fatalf("RootSessionHeaderName = %q", providerhttp.RootSessionHeaderName)
	}
	if providerhttp.MaxSessionHeaderBytes != 256 {
		t.Fatalf("MaxSessionHeaderBytes = %d", providerhttp.MaxSessionHeaderBytes)
	}
}

func TestValidSessionHeaderValue(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"empty", "", false},
		{"single", "a", true},
		{"printable_ascii_with_inner_space", "a b~!", true},
		{"tilde_boundary", "~", true},
		{"max_bytes", strings.Repeat("a", providerhttp.MaxSessionHeaderBytes), true},
		{"too_long", strings.Repeat("a", providerhttp.MaxSessionHeaderBytes+1), false},
		{"leading_space", " a", false},
		{"trailing_space", "a ", false},
		{"only_space", " ", false},
		{"internal_tab", "a\tb", false},
		{"control_char", "a\x1fb", false},
		{"nul", "a\x00b", false},
		{"cr", "a\rb", false},
		{"newline", "a\nb", false},
		{"del", "a\x7fb", false},
		{"non_ascii", "a\u00e9b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerhttp.ValidSessionHeaderValue(tc.value); got != tc.want {
				t.Errorf("ValidSessionHeaderValue(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}
