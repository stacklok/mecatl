package client

import "testing"

func TestValidateBrowserURL(t *testing.T) {
	good := []string{"https://consent.example/x?y=1", "http://127.0.0.1:9/x", "http://localhost:8080/", "http://[::1]:8080/x"}
	bad := []string{
		"", "-x", "-https://a.example/", "file:///etc/passwd", "javascript:alert(1)", "data:text/html,x", "ftp://a.example/",
		"http://a.example/", "http://127.0.0.1.example/", "https:///x", "https://", "//a.example/x", "a.example/x", "https://a.example/ x",
		"https://a.example/\n", "\x1bhttps://a.example/",
		"https://a.example/\u202etxt.exe", "https://a.example/\u200bx", "https://a.example/\u0085x", "https://a.example/\u2028x",
	}
	for _, u := range good {
		if err := ValidateBrowserURL(u); err != nil {
			t.Errorf("ValidateBrowserURL(%q) = %v, want nil", u, err)
		}
	}
	for _, u := range bad {
		if err := ValidateBrowserURL(u); err == nil {
			t.Errorf("ValidateBrowserURL(%q) = nil, want an error", u)
		}
	}
}
