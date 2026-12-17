package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
)

// errorCodeOf extracts the stable ErrorInfo.Reason a typed server error carries,
// which is the DISAMBIGUATOR a client switches on: the coarse gRPC status alone
// cannot separate a scoped deployment refusal from version skew.
func errorCodeOf(t *testing.T, st *status.Status) string {
	t.Helper()
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	t.Fatalf("no ErrorInfo detail on the status: %v", st.Proto())
	return ""
}

// httpGet issues a GET against srv and returns the status code and decoded body
// into v (v may be nil to skip decoding).
func httpGet(t *testing.T, srv *httptest.Server, path string, v any) int {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if v != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp.StatusCode
}

// eventually polls f every 20ms until it returns true or the deadline elapses.
// It mirrors internal/app.eventually (which is package-app-private) so this
// in-package-server_test e2e can poll the async fire's session to terminal.
func eventually(deadline time.Duration, f func() bool) bool {
	deadlineAt := time.Now().Add(deadline)
	for time.Now().Before(deadlineAt) {
		if f() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f()
}
