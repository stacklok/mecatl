package providerhttp_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestDefaultFailureMetadata(t *testing.T) {
	t.Parallel()
	retryable := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
	permanent := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}
	unknown := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}
	tests := []struct {
		class session.InvocationFailureClass
		want  modelexec.FailureMetadata
	}{
		{session.InvocationFailureRateLimit, retryable},
		{session.InvocationFailureUpstream, retryable},
		{session.InvocationFailureTimeout, retryable},
		{session.InvocationFailureContextOverflow, permanent},
		{session.InvocationFailureQuota, permanent},
		{session.InvocationFailureAuth, permanent},
		{session.InvocationFailureNotFound, permanent},
		{session.InvocationFailureInvalidRequest, permanent},
		{session.InvocationFailureContentPolicy, permanent},
		{session.InvocationFailureLocal, permanent},
		{session.InvocationFailureTransport, unknown},
		{session.InvocationFailureOther, unknown},
		{"", unknown},
		{"not-a-class", unknown},
	}
	for _, tt := range tests {
		t.Run(string(tt.class), func(t *testing.T) {
			t.Parallel()
			got := providerhttp.DefaultFailureMetadata(tt.class)
			if got != tt.want {
				t.Errorf("DefaultFailureMetadata(%q) = %+v, want %+v", tt.class, got, tt.want)
			}
			if err := got.Validate(); err != nil {
				t.Errorf("Validate() = %v", err)
			}
		})
	}
}

func TestClassifyHTTPStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status int
		want   session.InvocationFailureClass
	}{
		{401, session.InvocationFailureAuth},
		{403, session.InvocationFailureAuth},
		{402, session.InvocationFailureQuota},
		{404, session.InvocationFailureNotFound},
		{408, session.InvocationFailureTimeout},
		{504, session.InvocationFailureTimeout},
		{429, session.InvocationFailureRateLimit},
		{400, session.InvocationFailureInvalidRequest},
		{409, session.InvocationFailureInvalidRequest},
		{422, session.InvocationFailureInvalidRequest},
		{499, session.InvocationFailureInvalidRequest},
		{500, session.InvocationFailureUpstream},
		{502, session.InvocationFailureUpstream},
		{503, session.InvocationFailureUpstream},
		{599, session.InvocationFailureUpstream},
		{0, session.InvocationFailureOther},
		{200, session.InvocationFailureOther},
		{302, session.InvocationFailureOther},
		{399, session.InvocationFailureOther},
		{600, session.InvocationFailureOther},
	}
	for _, tt := range tests {
		if got := providerhttp.ClassifyHTTPStatus(tt.status); got != tt.want {
			t.Errorf("ClassifyHTTPStatus(%d) = %q, want %q", tt.status, got, tt.want)
		}
	}
}

func retryAfterHeader(values ...string) http.Header {
	h := http.Header{}
	for _, v := range values {
		h.Add("Retry-After", v)
	}
	return h
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return now }
	future := now.Add(90 * time.Second)
	maxDur := time.Duration(math.MaxInt64)
	maxSeconds := uint64(math.MaxInt64) / uint64(time.Second)

	tests := []struct {
		name   string
		header http.Header
		want   time.Duration
	}{
		{"nil header", nil, 0},
		{"absent", http.Header{}, 0},
		{"seconds", retryAfterHeader("120"), 120 * time.Second},
		{"seconds padded", retryAfterHeader("  7 "), 7 * time.Second},
		{"zero", retryAfterHeader("0"), 0},
		{"zero padded", retryAfterHeader("000"), 0},
		{"empty", retryAfterHeader(""), 0},
		{"whitespace", retryAfterHeader("   "), 0},
		{"max exact", retryAfterHeader(strconv.FormatUint(maxSeconds, 10)), time.Duration(maxSeconds) * time.Second},
		{"saturate just above", retryAfterHeader(strconv.FormatUint(maxSeconds+1, 10)), maxDur},
		{"saturate uint64 max", retryAfterHeader(strconv.FormatUint(math.MaxUint64, 10)), maxDur},
		{"saturate ErrRange digits", retryAfterHeader("99999999999999999999999999"), maxDur},
		{"negative", retryAfterHeader("-5"), 0},
		{"plus sign", retryAfterHeader("+5"), 0},
		{"fractional", retryAfterHeader("1.5"), 0},
		{"unit suffix", retryAfterHeader("5s"), 0},
		{"huge with suffix", retryAfterHeader("99999999999999999999999999s"), 0},
		{"huge negative", retryAfterHeader("-99999999999999999999999999"), 0},
		{"multiple headers", retryAfterHeader("5", "6"), 0},
		{"http-date RFC1123", retryAfterHeader(future.Format(http.TimeFormat)), 90 * time.Second},
		{"http-date RFC850", retryAfterHeader(future.Format(time.RFC850)), 90 * time.Second},
		{"http-date ANSIC", retryAfterHeader(future.Format(time.ANSIC)), 90 * time.Second},
		{"http-date now", retryAfterHeader(now.Format(http.TimeFormat)), 0},
		{"http-date past", retryAfterHeader(now.Add(-time.Hour).Format(http.TimeFormat)), 0},
		{"http-date far future saturates", retryAfterHeader(now.AddDate(400, 0, 0).Format(http.TimeFormat)), maxDur},
		{"http-date garbage", retryAfterHeader("tomorrow-ish"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := providerhttp.ParseRetryAfter(tt.header, clock); got != tt.want {
				t.Errorf("ParseRetryAfter = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("nil clock uses time.Now", func(t *testing.T) {
		t.Parallel()
		far := time.Now().Add(100 * 365 * 24 * time.Hour).UTC().Format(http.TimeFormat)
		got := providerhttp.ParseRetryAfter(retryAfterHeader(far), nil)
		if got < 99*365*24*time.Hour {
			t.Errorf("ParseRetryAfter = %v, want ~100y", got)
		}
		past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
		if got := providerhttp.ParseRetryAfter(retryAfterHeader(past), nil); got != 0 {
			t.Errorf("past date = %v, want 0", got)
		}
	})
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "canary timeout text" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return false }

type plainNetErr struct{}

func (plainNetErr) Error() string   { return "canary net text" }
func (plainNetErr) Timeout() bool   { return false }
func (plainNetErr) Temporary() bool { return false }

func TestClassifyTransportError(t *testing.T) {
	t.Parallel()
	const adapter = "test-adapter"

	var syntaxErr error
	if err := json.Unmarshal([]byte("{"), new(any)); !errors.As(err, new(*json.SyntaxError)) {
		t.Fatalf("setup: %v", err)
	} else {
		syntaxErr = err
	}
	var typeErr error
	if err := json.Unmarshal([]byte(`"s"`), new(int)); !errors.As(err, new(*json.UnmarshalTypeError)) {
		t.Fatalf("setup: %v", err)
	} else {
		typeErr = err
	}

	retryable := func(kind modelexec.TransportFailureKind) modelexec.FailureMetadata {
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: kind,
		}
	}
	timeoutMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
	localTLS := modelexec.FailureMetadata{
		RetryDisposition: modelexec.RetryDispositionPermanent, TransportKind: modelexec.TransportFailureTLS,
	}
	const (
		explTimeout   = adapter + " request timed out"
		explDecode    = adapter + " stream JSON decode failed"
		explLocalTLS  = adapter + " TLS trust or hostname verification failed"
		explTransport = adapter + " stream transport error"
	)

	tests := []struct {
		name      string
		err       error
		wantClass session.InvocationFailureClass
		wantExpl  string
		wantMeta  modelexec.FailureMetadata
	}{
		{"deadline exceeded", context.DeadlineExceeded, session.InvocationFailureTimeout, explTimeout, timeoutMeta},
		{"wrapped deadline", fmt.Errorf("wrap: %w", context.DeadlineExceeded), session.InvocationFailureTimeout, explTimeout, timeoutMeta},
		{"net timeout", timeoutNetErr{}, session.InvocationFailureTimeout, explTimeout, timeoutMeta},
		{
			"dial timeout beats connect",
			&net.OpError{Op: "dial", Net: "tcp", Err: timeoutNetErr{}},
			session.InvocationFailureTimeout, explTimeout, timeoutMeta,
		},
		{
			"json syntax",
			fmt.Errorf("wrap: %w", syntaxErr),
			session.InvocationFailureTransport, explDecode,
			retryable(modelexec.TransportFailureDecode),
		},
		{
			"json type",
			fmt.Errorf("wrap: %w", typeErr),
			session.InvocationFailureTransport, explDecode,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown, TransportKind: modelexec.TransportFailureDecode},
		},
		{
			"unknown authority via cert verification",
			&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
			session.InvocationFailureTransport, explLocalTLS, localTLS,
		},
		{
			"hostname via cert verification",
			&tls.CertificateVerificationError{Err: x509.HostnameError{Host: "canary-host.example"}},
			session.InvocationFailureTransport, explLocalTLS, localTLS,
		},
		{"bare hostname", fmt.Errorf("w: %w", x509.HostnameError{}), session.InvocationFailureTransport, explLocalTLS, localTLS},
		{"system roots", x509.SystemRootsError{}, session.InvocationFailureTransport, explLocalTLS, localTLS},
		{
			"tls record header",
			tls.RecordHeaderError{Msg: "bad"},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureTLS),
		},
		{
			"cert verification invalid",
			&tls.CertificateVerificationError{Err: x509.CertificateInvalidError{}},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureTLS),
		},
		{
			"cert invalid",
			x509.CertificateInvalidError{},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureTLS),
		},
		{"eof", io.EOF, session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureUnexpectedEOF)},
		{"unexpected eof", fmt.Errorf("w: %w", io.ErrUnexpectedEOF), session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureUnexpectedEOF)},
		{"dns", &net.DNSError{Err: "no such host", Name: "canary-host.example"}, session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureDNS)},
		{"econnreset", syscall.ECONNRESET, session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureConnectionReset)},
		{"epipe", fmt.Errorf("w: %w", syscall.EPIPE), session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureConnectionReset)},
		{"econnaborted", syscall.ECONNABORTED, session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureConnectionReset)},
		{
			"op dial",
			&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureConnect),
		},
		{
			"op connect",
			&net.OpError{Op: "connect", Net: "tcp", Err: errors.New("refused")},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureConnect),
		},
		{
			"op read without kind",
			&net.OpError{Op: "read", Net: "tcp", Err: errors.New("boom")},
			session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureNone),
		},
		{"generic net.Error", plainNetErr{}, session.InvocationFailureTransport, explTransport, retryable(modelexec.TransportFailureNone)},
		{
			"unknown error", errors.New("mystery"),
			session.InvocationFailureTransport, explTransport,
			modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fail, meta := providerhttp.ClassifyTransportError(adapter, tt.err, "req_123")
			if fail == nil || meta == nil {
				t.Fatalf("got (%v, %v)", fail, meta)
			}
			if fail.Class != tt.wantClass {
				t.Errorf("Class = %q, want %q", fail.Class, tt.wantClass)
			}
			if fail.Explanation == nil || *fail.Explanation != tt.wantExpl {
				t.Errorf("Explanation = %v, want %q", fail.Explanation, tt.wantExpl)
			}
			if fail.Evidence == nil || fail.Evidence.Correlation == nil || *fail.Evidence.Correlation != "req_123" {
				t.Errorf("Evidence = %+v, want correlation req_123", fail.Evidence)
			}
			if *meta != tt.wantMeta {
				t.Errorf("meta = %+v, want %+v", *meta, tt.wantMeta)
			}
			if err := meta.Validate(); err != nil {
				t.Errorf("meta.Validate() = %v", err)
			}
		})
	}
}

func TestClassifyTransportErrorEmptyAdapter(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		context.DeadlineExceeded:     "request timed out",
		io.EOF:                       "stream transport error",
		x509.UnknownAuthorityError{}: "TLS trust or hostname verification failed",
		&json.SyntaxError{}:          "stream JSON decode failed",
		&json.UnmarshalTypeError{Value: "x", Field: "f"}: "stream JSON decode failed",
	} {
		fail, _ := providerhttp.ClassifyTransportError("", err, "")
		if fail.Explanation == nil || *fail.Explanation != want {
			t.Errorf("%T: Explanation = %v, want %q", err, fail.Explanation, want)
		}
		if fail.Evidence != nil {
			t.Errorf("%T: Evidence = %+v, want nil", err, fail.Evidence)
		}
	}
}

func TestClassifyTransportErrorDoesNotLeak(t *testing.T) {
	t.Parallel()
	canaries := []string{"canary-host.example", "canary-subject", "canary-text", "canary bad id"}
	errs := []error{
		fmt.Errorf("canary-text: %w", context.DeadlineExceeded),
		&net.DNSError{Err: "canary-text", Name: "canary-host.example"},
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("canary-text canary-host.example")},
		&tls.CertificateVerificationError{Err: x509.HostnameError{Host: "canary-host.example"}},
		&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
		&json.SyntaxError{},
		errors.New("canary-text canary-subject canary-host.example"),
	}
	for _, err := range errs {
		fail, _ := providerhttp.ClassifyTransportError("a", err, "canary bad id")
		if fail.Evidence != nil {
			t.Errorf("%v: unsafe correlation attached: %+v", err, fail.Evidence)
		}
		blob := fmt.Sprintf("%+v %q", *fail, *fail.Explanation)
		for _, c := range canaries {
			if strings.Contains(blob, c) {
				t.Errorf("%v: failure leaks %q: %s", err, c, blob)
			}
		}
	}
}

func TestSafeToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in     string
		maxLen int
		want   string
	}{
		{"req_01-AZaz.09", 64, "req_01-AZaz.09"},
		{"abc", 3, "abc"},
		{"abcd", 3, ""},
		{"", 10, ""},
		{"abc", 0, ""},
		{"abc", -1, ""},
		{"a b", 10, ""},
		{"a/b", 10, ""},
		{"a\nb", 10, ""},
		{"a:b", 10, ""},
		{"é", 10, ""},
		{"a\x00", 10, ""},
	}
	for _, tt := range tests {
		if got := providerhttp.SafeToken(tt.in, tt.maxLen); got != tt.want {
			t.Errorf("SafeToken(%q, %d) = %q, want %q", tt.in, tt.maxLen, got, tt.want)
		}
	}
}

func TestCorrelationEvidence(t *testing.T) {
	t.Parallel()
	if providerhttp.MaxCorrelationIDBytes != 200 {
		t.Fatalf("MaxCorrelationIDBytes = %d", providerhttp.MaxCorrelationIDBytes)
	}
	// Detached: the returned string is its own copy of a substring of a larger
	// backing string. Compare by value and pointer identity of the field.
	backing := "xxxxreq_abcxxxx"
	raw := backing[4:11]
	ev := providerhttp.CorrelationEvidence(raw)
	if ev == nil || ev.Correlation == nil || *ev.Correlation != "req_abc" {
		t.Fatalf("CorrelationEvidence(%q) = %+v", raw, ev)
	}
	if unsafe.StringData(*ev.Correlation) == unsafe.StringData(raw) {
		t.Error("correlation shares backing memory with the input")
	}

	atLimit := strings.Repeat("a", providerhttp.MaxCorrelationIDBytes)
	if ev := providerhttp.CorrelationEvidence(atLimit); ev == nil || *ev.Correlation != atLimit {
		t.Errorf("at-limit id rejected: %+v", ev)
	}
	for _, bad := range []string{"", atLimit + "a", "has space", "a/b", "line\nbreak"} {
		if ev := providerhttp.CorrelationEvidence(bad); ev != nil {
			t.Errorf("CorrelationEvidence(%q) = %+v, want nil", bad, ev)
		}
	}
}

func TestNewObservedFailure(t *testing.T) {
	t.Parallel()
	fail := providerhttp.NewObservedFailure(session.InvocationFailureAuth, "fixed text", "req-1")
	if fail.Class != session.InvocationFailureAuth {
		t.Errorf("Class = %q", fail.Class)
	}
	if fail.Explanation == nil || *fail.Explanation != "fixed text" {
		t.Errorf("Explanation = %v", fail.Explanation)
	}
	if fail.Evidence == nil || fail.Evidence.Correlation == nil || *fail.Evidence.Correlation != "req-1" {
		t.Errorf("Evidence = %+v", fail.Evidence)
	}

	fail = providerhttp.NewObservedFailure(session.InvocationFailureOther, "x", "bad id!")
	if fail.Evidence != nil {
		t.Errorf("unsafe correlation attached: %+v", fail.Evidence)
	}
	if fail.Explanation == nil || *fail.Explanation != "x" {
		t.Errorf("Explanation = %v", fail.Explanation)
	}
}
