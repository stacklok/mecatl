package server

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/session"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// TestLeaseReleaseWhenIdleGRPCControlRecordsStatusBeforeReleasing pins the order for a
// control that resolves the authorization without a continuation: the relay
// appends the authoritative status event, and only then does the lease go. With
// the lease released first, that append is refused and logs a warning.
func TestLeaseReleaseWhenIdleGRPCControlRecordsStatusBeforeReleasing(t *testing.T) {
	// The broker has lost the transaction, so either control settles it as
	// interrupted and starts no continuation.
	for name, run := range map[string]func(h *HarnessServer, id session.SessionID, authorizationID string) error{
		"recheck": func(h *HarnessServer, id session.SessionID, authorizationID string) error {
			return h.RecheckMcpAuthorization(&recheckAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.RecheckMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: authorizationID}}})
		},
		"cancel": func(h *HarnessServer, id session.SessionID, authorizationID string) error {
			return h.CancelMcpAuthorization(&cancelAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.CancelMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: authorizationID}}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			timers := newTimerRecorder()
			f, lease, id := parkedForAuthorization(t, session.AuthorizationPending, brokercontract.ErrStateUnavailable, newExpiryClock().Now, timers.factory)
			<-timers.created
			f.svc.cfg.EventLog = memstore.NewEventLog()
			diag := &lifecycleDiagnostics{}
			f.svc.cfg.Diagnostics = diag

			if err := run(NewHarnessServer(f.svc), id, f.pending.Authorization.ID); err != nil {
				t.Fatal(err)
			}
			if diag.contains("event log append failed") {
				t.Fatal("the relay's status append was refused: the lease was released before it")
			}
			if got := lease.releases.Load(); got != 1 {
				t.Fatalf("lease releases = %d, want 1", got)
			}
			if !lease.free(t, id) {
				t.Fatal("lease still held after the control resolved the authorization")
			}
			if authorizationExpiryArmed(f.svc, id) {
				t.Fatal("the expiry timer of a resolved authorization was left armed")
			}
		})
	}
}

// TestLeaseReleaseWhenIdleGRPCControlThatSettlesNothingReleases covers the controls
// the gRPC handlers leave the release of to themselves: a refused control and a
// poll that finds the authorization still pending must not pin the lease.
func TestLeaseReleaseWhenIdleGRPCControlThatSettlesNothingReleases(t *testing.T) {
	for name, tc := range map[string]struct {
		authorizationID func(lifecycleFixture) string
		wantErr         bool
	}{
		"stale":         {func(lifecycleFixture) string { return "authorization:stale" }, true},
		"still pending": {func(f lifecycleFixture) string { return f.pending.Authorization.ID }, false},
	} {
		for _, verb := range []string{"recheck", "cancel"} {
			if verb == "cancel" && !tc.wantErr {
				continue // a cancel of a live authorization settles it
			}
			t.Run(name+" "+verb, func(t *testing.T) {
				f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
				// This replica holds nothing for the session: it gave its lease up
				// and the control takes it again.
				f.svc.releaseLease(id)
				before := lease.releases.Load()
				h := NewHarnessServer(f.svc)
				var err error
				if verb == "recheck" {
					err = h.RecheckMcpAuthorization(&recheckAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.RecheckMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: tc.authorizationID(f)}}})
				} else {
					err = h.CancelMcpAuthorization(&cancelAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.CancelMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: tc.authorizationID(f)}}})
				}
				if tc.wantErr && err == nil {
					t.Fatal("the control succeeded, want it refused")
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("control = %v", err)
				}
				if !lease.free(t, id) {
					t.Fatalf("a gRPC control that settled nothing left this replica holding the lease (releases since: %d)", lease.releases.Load()-before)
				}
			})
		}
	}
}

// TestLeaseReleaseWhenIdleGRPCControlFromANonOwnerKeepsTheLease pins that a caller who
// does not own the session cannot make this replica drop a lease it holds: the
// owner check refuses the control before it takes the lock or the lease, so
// nothing is released for it.
func TestLeaseReleaseWhenIdleGRPCControlFromANonOwnerKeepsTheLease(t *testing.T) {
	f, lease, id := leaseReleaseWhenIdleFixture(t, session.AuthorizationPending, nil, newExpiryClock().Now, newTimerRecorder().factory)
	alice := &session.Principal{Issuer: "https://issuer.example", Subject: "alice", GrantType: session.GrantTypeUser}
	bob := &session.Principal{Issuer: alice.Issuer, Subject: "bob", GrantType: session.GrantTypeUser}
	sess, err := f.store.Load(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	sess.Owner = alice
	if err := f.store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	f.svc.cfg.OwnershipEnforced = true
	// The lease is held on purpose, with no run and no timer to show for it.
	if lease.free(t, id) {
		t.Fatal("precondition: this replica should hold the lease")
	}
	bobCtx := session.WithPrincipal(t.Context(), bob)
	h := NewHarnessServer(f.svc)
	for name, run := range map[string]func() error{
		"recheck": func() error {
			return h.RecheckMcpAuthorization(&recheckAuthorizationStream{ctx: bobCtx, requests: []*mecatlv1.RecheckMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: f.pending.Authorization.ID}}})
		},
		"cancel": func() error {
			return h.CancelMcpAuthorization(&cancelAuthorizationStream{ctx: bobCtx, requests: []*mecatlv1.CancelMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: f.pending.Authorization.ID}}})
		},
	} {
		if err := run(); status.Code(err) != codes.NotFound {
			t.Fatalf("%s from a non-owner = %v, want NotFound", name, err)
		}
		if got := lease.releases.Load(); got != 0 {
			t.Fatalf("%s from a non-owner released the lease (%d releases)", name, got)
		}
	}
}
