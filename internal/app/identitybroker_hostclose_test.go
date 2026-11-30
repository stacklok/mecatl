package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// TestIdentityBrokerClosedHostSessionRecords pins, through the real
// toolhive-core audit logger, what a close by host session leaves in the
// audit file: late opens of the closed incarnation are refused with the
// first failing check, check 1 before the closed host session's check 4,
// and pair no broker session; a later close of that incarnation leaves the
// broker session of the host session created again open, with no close
// event.
func TestIdentityBrokerClosedHostSessionRecords(t *testing.T) {
	g := buildWithRealAS1(t, false, nil, nil)
	broker := g.built.IdentityBroker
	const host = "hostS42"
	deleted, recreated := string(session.NewIncarnationID()), string(session.NewIncarnationID())
	open := func(inc string, owner identitybroker.Owner, token identitybroker.Token) (identitybroker.Session, error) {
		return broker.OpenSession(t.Context(), identitybroker.OpenSessionRequest{HostSessionID: host, Incarnation: inc, Owner: owner, AccessToken: token})
	}
	closeHost := func(inc string) {
		t.Helper()
		if err := broker.CloseSession(t.Context(), identitybroker.CloseSessionRequest{
			RootHostSessionID: host, RootHostIncarnation: inc, Reason: identitybroker.ReasonSessionClosed,
		}); err != nil {
			t.Fatalf("closing %s: %v", inc, err)
		}
	}

	first, err := open(deleted, g.owner(), g.access)
	if err != nil || !first.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want a session holding a grant", first, err)
	}
	closeHost(deleted)
	// A late open reporting another owner than its token's fails check 1.
	other := identitybroker.Owner{Issuer: g.owner().Issuer, Subject: "bob-117"}
	_, err = open(deleted, other, g.access)
	wantBrokerError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonOwnerMismatch)
	// One that passes checks 1 and 2 fails check 4, before the converted
	// token's token_used.
	_, err = open(deleted, g.owner(), g.access)
	wantBrokerError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
	// The host session created again opens, and a late close of the deleted
	// incarnation leaves it open.
	again, err := open(recreated, g.owner(), identitybroker.Token{})
	if err != nil {
		t.Fatalf("open of the host session created again: %v", err)
	}
	closeHost(deleted)
	found, ok, err := broker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: host})
	if err != nil || !ok || found.ID != again.ID {
		t.Fatalf("FindSession = %+v, %v, %v; want %s open", found, ok, err, again.ID)
	}
	// Refusals and closes are queued; Close sends them.
	g.built.Close()

	// A success waits for its record and a refusal is queued, so the file
	// does not hold them in call order.
	type want struct{ outcome, incarnation, reason, session string }
	var got []want
	for _, ev := range readAudit(t, g.auditFile, identitybroker.TypeSessionOpen) {
		d := ev.data()
		w := want{outcome: ev.str("outcome")}
		w.incarnation, _ = d["incarnation"].(string)
		w.reason, _ = d["reason"].(string)
		w.session, _ = d["session_id"].(string)
		if w.outcome == "denied" && d["new_session"] != false {
			t.Fatalf("refused open event %v pairs a new session", ev)
		}
		got = append(got, w)
	}
	wants := []want{
		{"success", deleted, "", first.ID},
		{"denied", deleted, string(identitybroker.ReasonOwnerMismatch), ""},
		{"denied", deleted, string(identitybroker.ReasonSessionClosed), ""},
		{"success", recreated, "", again.ID},
	}
	sortWants := func(ws []want) {
		slices.SortFunc(ws, func(a, b want) int {
			return strings.Compare(a.outcome+a.incarnation+a.reason, b.outcome+b.incarnation+b.reason)
		})
	}
	sortWants(got)
	sortWants(wants)
	if !slices.Equal(got, wants) {
		t.Fatalf("session open events = %+v, want %+v", got, wants)
	}
	closes := readAudit(t, g.auditFile, identitybroker.TypeSessionClose)
	if len(closes) != 1 || closes[0].data()["session_id"] != first.ID || closes[0].data()["cause"] != string(identitybroker.CloseRequested) {
		t.Fatalf("session close events = %v, want only the requested close of %s", closes, first.ID)
	}
}
