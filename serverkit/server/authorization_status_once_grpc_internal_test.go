package server

import (
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

func countAuthorizationEvents(t *testing.T, log port.EventLog, id session.SessionID, typ session.EventType) int {
	t.Helper()
	n := 0
	for ev, err := range log.Read(t.Context(), id) {
		if err != nil {
			t.Fatalf("read event log: %v", err)
		}
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// TestGRPCControlWithoutContinuationRecordsItsStatusOnce covers a control that
// starts no continuation. The service has appended a terminal resolution, and the
// parked run appended the required event, before the relay records the status; a
// second copy of either makes the log unreconstructable (eventsource.Fold rejects
// a resolved event with no open lifecycle and a reused authorization id).
func TestGRPCControlWithoutContinuationRecordsItsStatusOnce(t *testing.T) {
	recheck := func(h *HarnessServer, id session.SessionID, authorizationID string) error {
		return h.RecheckMcpAuthorization(&recheckAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.RecheckMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: authorizationID}}})
	}
	cancel := func(h *HarnessServer, id session.SessionID, authorizationID string) error {
		return h.CancelMcpAuthorization(&cancelAuthorizationStream{ctx: t.Context(), requests: []*mecatlv1.CancelMcpAuthorizationRequest{{SessionId: string(id), AuthorizationId: authorizationID}}})
	}
	tests := []struct {
		name      string
		attachErr error
		control   func(*HarnessServer, session.SessionID, string) error
		wantType  session.EventType
	}{
		{"resolved by recheck", brokercontract.ErrStateUnavailable, recheck, session.EvAuthorizationResolved},
		{"resolved by cancel", brokercontract.ErrStateUnavailable, cancel, session.EvAuthorizationResolved},
		{"still pending", nil, recheck, session.EvAuthorizationRequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t, session.AuthorizationPending, tc.attachErr, time.Now, nil)
			log := memstore.NewEventLog()
			f.svc.cfg.EventLog = log
			id := session.SessionID("authorization-session")
			// The parked run logged the required event when it parked.
			if err := f.svc.ensureAuthorizationRequiredLogged(t.Context(), id, f.pending); err != nil {
				t.Fatal(err)
			}
			if err := tc.control(NewHarnessServer(f.svc), id, f.pending.Authorization.ID); err != nil {
				t.Fatal(err)
			}
			if got := countAuthorizationEvents(t, log, id, tc.wantType); got != 1 {
				t.Fatalf("%s events = %d, want 1", tc.wantType, got)
			}
		})
	}
}
