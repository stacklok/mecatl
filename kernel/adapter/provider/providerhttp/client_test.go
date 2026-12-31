package providerhttp_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
)

func TestGuardHTTPClientNilBuildsDefault(t *testing.T) {
	t.Parallel()
	c := providerhttp.GuardHTTPClient(nil)
	if c == nil {
		t.Fatal("GuardHTTPClient(nil) = nil")
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", c.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("default transport must be cloned, not shared")
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}
	if providerhttp.DefaultResponseHeaderTimeout != 60*time.Second {
		t.Errorf("DefaultResponseHeaderTimeout = %v", providerhttp.DefaultResponseHeaderTimeout)
	}
	if c.CheckRedirect == nil {
		t.Fatal("CheckRedirect = nil")
	}
	if err := c.CheckRedirect(nil, nil); !errors.Is(err, providerhttp.ErrRedirectRefused) {
		t.Errorf("CheckRedirect err = %v, want ErrRedirectRefused", err)
	}
	if other := providerhttp.GuardHTTPClient(nil); other == c || other.Transport == c.Transport {
		t.Error("each nil call must build a fresh client and transport")
	}
}

func TestGuardHTTPClientRefusesRedirectsEndToEnd(t *testing.T) {
	t.Parallel()
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetHits++ }))
	t.Cleanup(target.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	for name, client := range map[string]*http.Client{
		"nil":    providerhttp.GuardHTTPClient(nil),
		"custom": providerhttp.GuardHTTPClient(&http.Client{}),
	} {
		req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Api-Key", "k")
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, providerhttp.ErrRedirectRefused) {
			t.Errorf("%s: err = %v, want ErrRedirectRefused", name, err)
		}
	}
	if targetHits != 0 {
		t.Errorf("redirect target hit %d times, want 0", targetHits)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGuardHTTPClientNilCheckRedirectCopiesWithoutMutating(t *testing.T) {
	t.Parallel()
	rt := roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unused") })
	orig := &http.Client{Transport: rt, Timeout: 7 * time.Second}

	got := providerhttp.GuardHTTPClient(orig)
	if got == orig {
		t.Fatal("expected a copy, got the caller's client")
	}
	if orig.CheckRedirect != nil {
		t.Error("caller's CheckRedirect was mutated")
	}
	if got.Timeout != 7*time.Second {
		t.Errorf("Timeout = %v, want 7s", got.Timeout)
	}
	if _, ok := got.Transport.(roundTripperFunc); !ok {
		t.Errorf("Transport = %T, want caller's transport", got.Transport)
	}
	if err := got.CheckRedirect(nil, nil); !errors.Is(err, providerhttp.ErrRedirectRefused) {
		t.Errorf("CheckRedirect err = %v, want ErrRedirectRefused", err)
	}
}

func TestGuardHTTPClientExplicitCheckRedirectPreserved(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("caller policy")
	calls := 0
	orig := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		calls++
		return sentinel
	}}

	got := providerhttp.GuardHTTPClient(orig)
	if got != orig {
		t.Fatal("explicit CheckRedirect client must be returned unchanged")
	}
	if err := got.CheckRedirect(nil, nil); err != sentinel || calls != 1 {
		t.Errorf("CheckRedirect = (%v, calls %d), want caller's function", err, calls)
	}
}

func TestCapResponseBodyNilSafe(t *testing.T) {
	t.Parallel()
	providerhttp.CapResponseBody(nil, 10)
	res := &http.Response{StatusCode: http.StatusOK}
	providerhttp.CapResponseBody(res, 10)
	if res.Body != nil {
		t.Error("nil Body must stay nil")
	}
}

func readAllCapped(t *testing.T, status int, maxBytes int64, size int) ([]byte, error) {
	t.Helper()
	res := &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", size)))}
	providerhttp.CapResponseBody(res, maxBytes)
	return io.ReadAll(res.Body)
}

func wantMaxBytes(t *testing.T, err error, limit int64) {
	t.Helper()
	var mbe *http.MaxBytesError
	if !errors.As(err, &mbe) {
		t.Fatalf("err = %v, want *http.MaxBytesError", err)
	}
	if mbe.Limit != limit {
		t.Errorf("limit = %d, want %d", mbe.Limit, limit)
	}
}

func TestCapResponseBody(t *testing.T) {
	t.Parallel()

	t.Run("success caps at maxBytes", func(t *testing.T) {
		t.Parallel()
		got, err := readAllCapped(t, http.StatusOK, 10, 10)
		if err != nil || len(got) != 10 {
			t.Fatalf("at limit: len=%d err=%v", len(got), err)
		}
		_, err = readAllCapped(t, http.StatusOK, 10, 11)
		wantMaxBytes(t, err, 10)
	})
	t.Run("3xx and 399 stay unclamped above error cap", func(t *testing.T) {
		t.Parallel()
		errCap := providerhttp.DefaultMaxErrorResponseBytes
		for _, status := range []int{http.StatusFound, 399} {
			got, err := readAllCapped(t, status, 4*errCap, int(errCap)+1)
			if err != nil || int64(len(got)) != errCap+1 {
				t.Fatalf("status %d above error cap: len=%d err=%v", status, len(got), err)
			}
		}
		_, err := readAllCapped(t, http.StatusFound, 10, 11)
		wantMaxBytes(t, err, 10)
	})
	t.Run("400 and 5xx clamp to error cap when maxBytes larger", func(t *testing.T) {
		t.Parallel()
		limit := providerhttp.DefaultMaxErrorResponseBytes
		for _, status := range []int{http.StatusBadRequest, http.StatusBadGateway} {
			got, err := readAllCapped(t, status, 4*limit, int(limit))
			if err != nil || int64(len(got)) != limit {
				t.Fatalf("status %d at cap: len=%d err=%v", status, len(got), err)
			}
			_, err = readAllCapped(t, status, 4*limit, int(limit)+1)
			wantMaxBytes(t, err, limit)
		}
	})
	t.Run("error keeps smaller maxBytes", func(t *testing.T) {
		t.Parallel()
		_, err := readAllCapped(t, http.StatusBadRequest, 10, 11)
		wantMaxBytes(t, err, 10)
	})
	t.Run("zero and negative use default", func(t *testing.T) {
		t.Parallel()
		for _, max := range []int64{0, -5} {
			res := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("x"))}
			providerhttp.CapResponseBody(res, max)
			if _, err := io.ReadAll(res.Body); err != nil {
				t.Errorf("maxBytes=%d: %v", max, err)
			}
		}
		// Default success limit is DefaultMaxResponseBytes; with the error clamp
		// the zero default on an error response is the error cap.
		_, err := readAllCapped(t, http.StatusInternalServerError, 0, int(providerhttp.DefaultMaxErrorResponseBytes)+1)
		wantMaxBytes(t, err, providerhttp.DefaultMaxErrorResponseBytes)
	})
	t.Run("default constants", func(t *testing.T) {
		t.Parallel()
		if providerhttp.DefaultMaxResponseBytes != 64<<20 || providerhttp.DefaultMaxErrorResponseBytes != 1<<20 {
			t.Errorf("limits = %d/%d", providerhttp.DefaultMaxResponseBytes, providerhttp.DefaultMaxErrorResponseBytes)
		}
	})
}

func TestCapResponseBodyDefaultLimitValue(t *testing.T) {
	t.Parallel()
	// A zero maxBytes success body must enforce exactly DefaultMaxResponseBytes;
	// probe the limit without allocating 64 MiB by reading past it lazily.
	res := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(zeroReader{})}
	providerhttp.CapResponseBody(res, 0)
	n, err := io.Copy(io.Discard, res.Body)
	wantMaxBytes(t, err, providerhttp.DefaultMaxResponseBytes)
	if n != providerhttp.DefaultMaxResponseBytes {
		t.Errorf("read %d bytes, want %d", n, providerhttp.DefaultMaxResponseBytes)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
