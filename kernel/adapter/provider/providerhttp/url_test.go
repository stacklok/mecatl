package providerhttp_test

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
)

func TestValidateBaseURLAccepts(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://api.example.com",
		"https://api.example.com:8443/v1/",
		"http://localhost",
		"http://LOCALHOST:8080",
		"http://127.0.0.1:8080",
		"http://[::1]:8080",
	} {
		if err := providerhttp.ValidateBaseURL("x", raw); err != nil {
			t.Errorf("ValidateBaseURL(%q) = %v, want nil", raw, err)
		}
	}
}

func TestValidateBaseURLRejects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"invalid control char", "https://exa\x7fmple.com", "base URL is invalid"},
		{"invalid newline", "https://example.com/\n", "base URL is invalid"},
		{"empty", "", "base URL requires a host"},
		{"no host", "https:///path", "base URL requires a host"},
		{"relative", "api.example.com", "base URL requires a host"},
		{"userinfo", "https://user:pass@example.com", "base URL must not contain credentials"},
		{"user only", "https://user@example.com", "base URL must not contain credentials"},
		{"query", "https://example.com?a=b", "base URL must not contain a query"},
		{"bare query", "https://example.com/?", "base URL must not contain a query"},
		{"fragment", "https://example.com#frag", "base URL must not contain a fragment"},
		{"bare fragment", "https://example.com/#", "base URL must not contain a fragment"},
		{"http non-loopback", "http://example.com", "base URL must use https for non-loopback hosts"},
		{"http non-loopback ip", "http://10.0.0.1", "base URL must use https for non-loopback hosts"},
		{"http non-loopback ipv6", "http://[2001:db8::1]:8080", "base URL must use https for non-loopback hosts"},
		{"http localhost trailing dot", "http://localhost.:8080", "base URL must use https for non-loopback hosts"},
		{"http link-local ipv6 zone", "http://[fe80::1%25eth0]:8080", "base URL must use https for non-loopback hosts"},
		{"ftp", "ftp://example.com", "base URL scheme must be https"},
		{"no scheme", "//example.com", "base URL scheme must be https"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := providerhttp.ValidateBaseURL("kernel-x", tt.raw)
			if err == nil {
				t.Fatalf("ValidateBaseURL(%q) = nil, want error", tt.raw)
			}
			if want := "kernel-x " + tt.want; err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
		})
	}
}

func TestValidateBaseURLAdapterPrefix(t *testing.T) {
	t.Parallel()
	err := providerhttp.ValidateBaseURL("", "ftp://example.com")
	if err == nil || err.Error() != "base URL scheme must be https" {
		t.Fatalf("empty adapter error = %v", err)
	}
	err = providerhttp.ValidateBaseURL("openai-responses", "ftp://example.com")
	if err == nil || err.Error() != "openai-responses base URL scheme must be https" {
		t.Fatalf("adapter error = %v", err)
	}
}

func TestValidateBaseURLDoesNotLeak(t *testing.T) {
	t.Parallel()
	canaries := []string{"s3cretUser", "s3cretPass", "canary-host.example", "canary-path", "canary-query"}
	for _, raw := range []string{
		"https://s3cretUser:s3cretPass@canary-host.example/canary-path",
		"https://canary-host.example/canary-path?k=canary-query",
		"http://canary-host.example/canary-path",
		"ftp://canary-host.example/canary-path",
		"https://canary-host.example/canary-path#canary-query",
		"https://canary-host.example/canary-path\x00",
	} {
		err := providerhttp.ValidateBaseURL("x", raw)
		if err == nil {
			t.Fatalf("ValidateBaseURL(%q) = nil", raw)
		}
		for _, c := range canaries {
			if strings.Contains(err.Error(), c) {
				t.Errorf("error %q leaks %q", err, c)
			}
		}
	}
}
