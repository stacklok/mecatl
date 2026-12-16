package server

import (
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
)

// newLeasedEnrollmentService builds the workspace enrollment service with a
// lease and LeaseReleaseWhenIdle set to releaseWhenIdle.
func newLeasedEnrollmentService(t *testing.T, releaseWhenIdle bool) (*Service, *releaseTallyLease, *session.Session) {
	t.Helper()
	lease := newReleaseTallyLease()
	svc, _, created := newWorkspaceEnrollmentServiceWithStore(t, false, memstore.New(), func(cfg *Config) {
		cfg.SessionLease = lease
		cfg.LeaseOwner = "enrollment-owner"
		cfg.LeaseReleaseWhenIdle = releaseWhenIdle
	})
	return svc, lease, created
}

// TestLeaseReleaseWhenIdleWorkspaceEnrollmentControlsGiveBackTheirLease: the
// workspace enrollment controls start no run. Under LeaseReleaseWhenIdle each
// gives back the lease it took, so a replica that served one does not pin the
// session; with the option off the lease stays held as before.
func TestLeaseReleaseWhenIdleWorkspaceEnrollmentControlsGiveBackTheirLease(t *testing.T) {
	t.Run("connect, retry and cancel", func(t *testing.T) {
		svc, lease, created := newLeasedEnrollmentService(t, true)
		started, err := svc.ConnectWorkspaceServices(t.Context(), created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !lease.free(t, created.ID) {
			t.Fatal("ConnectWorkspaceServices kept the lease it took")
		}
		retried, err := svc.RetryWorkspaceEnrollment(t.Context(), created.ID, started.Ref.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !lease.free(t, created.ID) {
			t.Fatal("RetryWorkspaceEnrollment kept the lease it took")
		}
		if _, err := svc.CancelWorkspaceEnrollment(t.Context(), created.ID, retried.Ref.ID); err != nil {
			t.Fatal(err)
		}
		if !lease.free(t, created.ID) {
			t.Fatal("CancelWorkspaceEnrollment kept the lease it took")
		}
		if got := lease.releases.Load(); got != 3 {
			t.Fatalf("lease releases = %d, want 3", got)
		}
	})
	t.Run("a lease held before stays held", func(t *testing.T) {
		svc, lease, created := newLeasedEnrollmentService(t, true)
		if err := svc.acquireLease(t.Context(), created.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ConnectWorkspaceServices(t.Context(), created.ID); err != nil {
			t.Fatal(err)
		}
		if got := lease.releases.Load(); got != 0 || lease.free(t, created.ID) {
			t.Fatalf("ConnectWorkspaceServices released a lease it did not take (releases=%d)", got)
		}
	})
	t.Run("option off keeps the lease", func(t *testing.T) {
		svc, lease, created := newLeasedEnrollmentService(t, false)
		if _, err := svc.ConnectWorkspaceServices(t.Context(), created.ID); err != nil {
			t.Fatal(err)
		}
		if got := lease.releases.Load(); got != 0 || lease.free(t, created.ID) {
			t.Fatalf("with LeaseReleaseWhenIdle off, ConnectWorkspaceServices released the lease (releases=%d)", got)
		}
	})
}
