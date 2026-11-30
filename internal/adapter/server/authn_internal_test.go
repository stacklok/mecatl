package server

import (
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
)

func TestAuthAcceptedObservationsOnce(t *testing.T) {
	observations := &authAcceptedObservations{}

	for _, tc := range []struct {
		name      string
		category  authObservationCategory
		transport authObservationTransport
		want      *sync.Once
	}{
		{
			name:      "static bearer over gRPC",
			category:  authCategoryStaticBearer,
			transport: authTransportGRPC,
			want:      &observations.staticGRPC,
		},
		{
			name:      "static bearer over HTTP",
			category:  authCategoryStaticBearer,
			transport: authTransportHTTP,
			want:      &observations.staticHTTP,
		},
		{
			name:      "validated identity over gRPC",
			category:  authCategoryValidatedIdentity,
			transport: authTransportGRPC,
			want:      &observations.identityGRPC,
		},
		{
			name:      "validated identity over HTTP",
			category:  authCategoryValidatedIdentity,
			transport: authTransportHTTP,
			want:      &observations.identityHTTP,
		},
		{
			name:      "unknown category",
			category:  authObservationCategory("unknown"),
			transport: authTransportGRPC,
		},
		{
			name:      "unknown transport",
			category:  authCategoryStaticBearer,
			transport: authObservationTransport("unknown"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := observations.once(tc.category, tc.transport); got != tc.want {
				t.Fatalf("once(%q, %q) = %p, want %p", tc.category, tc.transport, got, tc.want)
			}
		})
	}
}

// TestAuditVerdictMapsEveryEdgeStatus pins each status the edge ends a
// request with to its audit outcome and code: a cancellation or rate limit
// must never read as a rejected bearer.
func TestAuditVerdictMapsEveryEdgeStatus(t *testing.T) {
	for c, want := range map[codes.Code][2]string{
		codes.OK:                {"success", ""},
		codes.Unauthenticated:   {"denied", "bearer_rejected"},
		codes.ResourceExhausted: {"denied", "rate_limited"},
		codes.Unavailable:       {"error", "identity_unavailable"},
		codes.Canceled:          {"error", "canceled"},
		codes.DeadlineExceeded:  {"error", "deadline_exceeded"},
	} {
		if outcome, code := auditVerdict(c); outcome != want[0] || code != want[1] {
			t.Errorf("auditVerdict(%s) = %s, %q; want %s, %q", c, outcome, code, want[0], want[1])
		}
	}
}
