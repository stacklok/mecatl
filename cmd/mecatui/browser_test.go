package main

import (
	"context"
	"testing"
)

func TestNoBrowserDisplay(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	for _, tc := range []struct {
		name string
		goos string
		vars map[string]string
		want bool
	}{
		{"linux with X11", "linux", map[string]string{"DISPLAY": ":0"}, false},
		{"linux with Wayland", "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, false},
		{"linux headless", "linux", nil, true},
		{"macOS", "darwin", nil, false},
		{"windows", "windows", nil, false},
		{"ssh on macOS", "darwin", map[string]string{"SSH_CONNECTION": "1.2.3.4 1 5.6.7.8 22"}, true},
		{"ssh on linux with a display", "linux", map[string]string{"SSH_CONNECTION": "x", "DISPLAY": ":0"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := noBrowserDisplay(tc.goos, env(tc.vars)); got != tc.want {
				t.Fatalf("noBrowserDisplay = %t, want %t", got, tc.want)
			}
		})
	}
}

// The URL is validated before a launcher is started (the rules themselves are
// tested in client); an unsafe URL must fail without running anything.
func TestOpenBrowserURLRefusesUnsafeURLs(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "-oProxyCommand=x"} {
		if err := openBrowserURL(context.Background(), u); err == nil {
			t.Errorf("openBrowserURL(%q) = nil, want a refusal", u)
		}
	}
}
