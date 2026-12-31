package providerhttp

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
)

// ValidateBaseURL accepts an https base URL for any host and an http base URL
// only for loopback hosts, so credentials are never sent in cleartext
// off-host. It rejects parse failures, a missing host, userinfo, a query
// (including a bare "?"), a fragment (including a bare "#"), and other
// schemes.
//
// Errors are fixed sentences prefixed with adapter (when non-empty) and never
// echo raw, hostnames, paths, or credentials.
func ValidateBaseURL(adapter, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return baseURLError(adapter, "base URL is invalid")
	}
	host := u.Hostname()
	switch {
	case host == "":
		return baseURLError(adapter, "base URL requires a host")
	case u.User != nil:
		return baseURLError(adapter, "base URL must not contain credentials")
	case u.RawQuery != "" || u.ForceQuery:
		return baseURLError(adapter, "base URL must not contain a query")
	// url.URL cannot represent an empty fragment, so check the raw text directly
	// (any parsed fragment also requires '#' in raw).
	case strings.Contains(raw, "#"):
		return baseURLError(adapter, "base URL must not contain a fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(host) {
			return nil
		}
		return baseURLError(adapter, "base URL must use https for non-loopback hosts")
	default:
		return baseURLError(adapter, "base URL scheme must be https")
	}
}

// --- Package-internal caller surface ---

// prefixAdapter returns text prefixed with "adapter " when adapter is non-empty.
func prefixAdapter(adapter, text string) string {
	if adapter == "" {
		return text
	}
	return adapter + " " + text
}

// --- File-private helpers ---

func baseURLError(adapter, text string) error {
	return errors.New(prefixAdapter(adapter, text))
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
