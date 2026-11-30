package identitybroker_test

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

// incRecreated is the incarnation of openHost created again under its ID
// after a delete.
const incRecreated = "inc_zbcdefghijklmnopqrstuvwxya"

// closeHost closes inc of openHost, as mecak8s does when it deletes that host
// session.
func closeHost(t *testing.T, f *recordFixture, inc string) {
	t.Helper()
	if err := f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{
		RootHostSessionID: openHost, RootHostIncarnation: inc, Reason: identitybroker.ReasonSessionClosed,
	}); err != nil {
		t.Fatalf("closing %s of the host session: %v", inc, err)
	}
}

// openInc opens inc of openHost for owner, presenting token.
func openInc(f *recordFixture, inc string, owner identitybroker.Owner, token identitybroker.Token) (identitybroker.Session, error) {
	return f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: openHost, Incarnation: inc, Owner: owner, AccessToken: token,
	})
}

// TestSessionOpenChecksAClosedHostSessionFourth pins the order of the
// broker's checks at session open (credentials-and-lifecycle.md step (3)):
// an open of a closed host session's incarnation that also fails the
// pairing checks or check 1 gets that check's refusal, not session_closed;
// one that passes them gets session_closed. None calls AS-1 or pairs a
// session, and each is recorded with its reason. Check 2 cannot fail with the
// mark set: the close that set it closed the incarnation's broker session, and
// another incarnation's fails the pairing checks first.
func TestSessionOpenChecksAClosedHostSessionFourth(t *testing.T) {
	bob := identitybroker.Owner{Issuer: testOwner.Issuer, Subject: "bob-117"}
	tests := []struct {
		name string
		// open runs after the close of openIncarnation and makes the late
		// open of it.
		open   func(t *testing.T, f *recordFixture) (identitybroker.Session, error)
		code   identitybroker.Code
		reason identitybroker.Reason
	}{
		{name: "check 1, another user's token", open: func(t *testing.T, f *recordFixture) (identitybroker.Session, error) {
			return f.open(openHost, testOwner, userToken(t, bob))
		}, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonOwnerMismatch},
		{name: "check 1, a token with no iss_sub sub_id", open: func(_ *testing.T, f *recordFixture) (identitybroker.Session, error) {
			return f.open(openHost, testOwner, identitybroker.NewToken("not-a-jwt"))
		}, code: identitybroker.CodeUnauthenticated, reason: identitybroker.ReasonSubjectInvalid},
		{name: "pairing, the host session created again for another owner", open: func(t *testing.T, f *recordFixture) (identitybroker.Session, error) {
			if _, err := openInc(f, incRecreated, bob, identitybroker.Token{}); err != nil {
				t.Fatal(err)
			}
			return f.open(openHost, testOwner, userToken(t, testOwner))
		}, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonSessionOwned},
		{name: "pairing, the host session created again", open: func(t *testing.T, f *recordFixture) (identitybroker.Session, error) {
			if _, err := openInc(f, incRecreated, testOwner, identitybroker.Token{}); err != nil {
				t.Fatal(err)
			}
			return f.open(openHost, testOwner, identitybroker.Token{})
		}, code: identitybroker.CodeAlreadyExists},
		{name: "pairing, another workload's broker session", open: func(t *testing.T, f *recordFixture) (identitybroker.Session, error) {
			other := identitybroker.Workload{Name: "system:serviceaccount:other:other"}
			if _, err := f.b.OpenSession(context.Background(), other, identitybroker.OpenSessionRequest{
				HostSessionID: openHost, Incarnation: openIncarnation, Owner: testOwner,
			}); err != nil {
				t.Fatal(err)
			}
			return f.open(openHost, testOwner, userToken(t, testOwner))
		}, code: identitybroker.CodePermissionDenied},
		{name: "check 4 alone, with a token", open: func(t *testing.T, f *recordFixture) (identitybroker.Session, error) {
			return f.open(openHost, testOwner, userToken(t, testOwner))
		}, code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSessionClosed},
		{name: "check 4 alone, without a token", open: func(_ *testing.T, f *recordFixture) (identitybroker.Session, error) {
			return f.open(openHost, testOwner, identitybroker.Token{})
		}, code: identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonSessionClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRecordFixture(t)
			if _, err := f.open(openHost, testOwner, userToken(t, testOwner)); err != nil {
				t.Fatal(err)
			}
			closeHost(t, f, openIncarnation)
			exchanges, closes := f.as1.count(), len(f.sink.Closes())
			_, err := tt.open(t, f)
			wantError(t, err, tt.code, tt.reason)
			if n := f.as1.count() - exchanges; n != 0 {
				t.Fatalf("AS-1 exchanges = %d, want none", n)
			}
			rec := f.lastOpen(t)
			if rec.Incarnation != openIncarnation || rec.Code != tt.code || rec.Reason != tt.reason ||
				rec.Outcome != identitybroker.OutcomeDenied || rec.NewSession {
				t.Fatalf("refused open record = %+v, want denied %s %s with no new session", rec, tt.code, tt.reason)
			}
			if n := len(f.sink.Closes()) - closes; n != 0 {
				t.Fatalf("%d close records after the refused open, want none: it paired no session", n)
			}
		})
	}
}

// TestAHostSessionCloseClosesOnlyItsIncarnation pins that a close by host
// session closes only the incarnation it names: a broker session of the host
// session created again under its ID stays open and gets no close record,
// whether it is open or still opening, and that incarnation keeps its
// delegation history, whether its broker session is open or closed.
func TestAHostSessionCloseClosesOnlyItsIncarnation(t *testing.T) {
	ctx := context.Background()

	t.Run("an open broker session of another incarnation", func(t *testing.T) {
		f := newRecordFixture(t)
		recreated, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
		if err != nil {
			t.Fatal(err)
		}
		main := f.registerMain(t, recreated)
		helper, err := f.b.RegisterAgent(ctx, testWorkload, helperRequest(recreated, main.Agent, incHelper))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.b.ReportDelegation(ctx, testWorkload, identitybroker.ReportDelegationRequest{
			SessionID: recreated.ID, DelegationID: "D41", DelegatingRun: "R41", DelegatingAgent: main.Agent,
			ReceivingRun: "R42", ReceivingAgent: helper.Agent, Owner: testOwner,
		}); err != nil {
			t.Fatal(err)
		}
		// A late close of the deleted incarnation.
		closeHost(t, f, openIncarnation)
		found, ok := findSession(t, f.b, openHost)
		if !ok || found.ID != recreated.ID || !found.HoldsRefreshToken {
			t.Fatalf("FindSession = %+v, %v; want %s open, holding its refresh token", found, ok, recreated.ID)
		}
		if closes := f.sink.Closes(); len(closes) != 0 {
			t.Fatalf("close records = %+v, want none", closes)
		}
		if n := identitybroker.PreviousReports(f.b, openHost); n != 1 {
			t.Fatalf("%d reports kept for the open incarnation, want 1", n)
		}
		// The closed incarnation is still refused.
		_, err = f.open(openHost, testOwner, identitybroker.Token{})
		wantError(t, err, identitybroker.CodeAlreadyExists, "")
		// A close of the open incarnation closes it and forgets its history.
		closeHost(t, f, incRecreated)
		if _, ok := findSession(t, f.b, openHost); ok {
			t.Fatal("a close of the open incarnation left it open")
		}
		closes := f.sink.Closes()
		if len(closes) != 1 || closes[0].SessionID != recreated.ID || closes[0].Cause != identitybroker.CloseRequested {
			t.Fatalf("close records = %+v, want the requested close of %s", closes, recreated.ID)
		}
		if n := identitybroker.PreviousReports(f.b, openHost); n != 0 {
			t.Fatalf("%d reports kept for the deleted host session, want none", n)
		}
	})

	t.Run("another incarnation's history while its broker session is closed", func(t *testing.T) {
		f := newRecordFixture(t)
		report := func(s identitybroker.Session) {
			t.Helper()
			main := f.registerMain(t, s)
			helper, err := f.b.RegisterAgent(ctx, testWorkload, helperRequest(s, main.Agent, incHelper))
			if err != nil {
				t.Fatal(err)
			}
			if err := f.b.ReportDelegation(ctx, testWorkload, identitybroker.ReportDelegationRequest{
				SessionID: s.ID, DelegationID: "D41", DelegatingRun: "R41", DelegatingAgent: main.Agent,
				ReceivingRun: "R42", ReceivingAgent: helper.Agent, Owner: testOwner,
			}); err != nil {
				t.Fatal(err)
			}
		}
		first, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
		if err != nil {
			t.Fatal(err)
		}
		report(first)
		// The recreated incarnation's broker session closes on its own, as
		// when its grant is lost, keeping its history; then a late close of
		// the deleted incarnation lands.
		identitybroker.CloseSessionWithReason(f.b, first.ID, identitybroker.ReasonSessionClosed)
		closeHost(t, f, openIncarnation)
		reopened, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
		if err != nil {
			t.Fatal(err)
		}
		report(reopened)
		d := f.sink.Delegations()
		if len(d) != 2 || d[1].SessionID != reopened.ID || d[1].PreviousRecord != d[0].AuditID {
			t.Fatalf("delegation records = %+v, want the report again to refer to %s", d, d[0].AuditID)
		}
	})

	t.Run("a new broker session of another incarnation still opening", func(t *testing.T) {
		f := newRecordFixture(t)
		// The late close lands while the recreated incarnation's open
		// converts its token.
		f.as1.answer = func(context.Context, int) (identitybroker.TokenExchangeResult, error) {
			closeHost(t, f, openIncarnation)
			return grantResult("rt-recreated"), nil
		}
		recreated, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
		if err != nil {
			t.Fatalf("open of the recreated incarnation during a close of the old one: %v", err)
		}
		if found, ok := findSession(t, f.b, openHost); !ok || found.ID != recreated.ID || !found.HoldsRefreshToken {
			t.Fatalf("FindSession = %+v, %v; want %s open, holding its refresh token", found, ok, recreated.ID)
		}
		opens := f.sink.Opens()
		if len(opens) != 1 || opens[0].Outcome != identitybroker.OutcomeSuccess || opens[0].SessionID != recreated.ID {
			t.Fatalf("open records = %+v, want the recreated incarnation's success", opens)
		}
		if closes := f.sink.Closes(); len(closes) != 0 {
			t.Fatalf("close records = %+v, want none", closes)
		}
	})
}

// TestAStandInDelegationKeepsItsHistoryAcrossAReopen pins how a stand-in
// delegation's history follows a host session incarnation. A member of a
// team created over the API, registered with a stand-in parent and delegated
// from a stand-in run, has its delegation reported again after the same
// incarnation's broker session closes and reopens: the report again refers to
// the first report and keeps the mark, and a late close of the host session's
// earlier, deleted incarnation leaves that history in place. Closing the
// incarnation itself forgets it.
func TestAStandInDelegationKeepsItsHistoryAcrossAReopen(t *testing.T) {
	ctx := context.Background()
	f := newRecordFixture(t)
	report := func(s identitybroker.Session) {
		t.Helper()
		main := f.registerMain(t, s)
		req := helperRequest(s, main.Agent, incMember)
		req.StandInParent = true
		member, err := f.b.RegisterAgent(ctx, testWorkload, req)
		if err != nil {
			t.Fatalf("RegisterAgent member: %v", err)
		}
		if err := f.b.ReportDelegation(ctx, testWorkload, identitybroker.ReportDelegationRequest{
			SessionID: s.ID, DelegationID: "D41", DelegatingRun: "RT1", DelegatingAgent: main.Agent,
			ReceivingRun: "R42", ReceivingAgent: member.Agent, Owner: testOwner, StandInDelegatingRun: true,
		}); err != nil {
			t.Fatalf("ReportDelegation: %v", err)
		}
	}
	first, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
	if err != nil {
		t.Fatal(err)
	}
	report(first)
	// The broker session closes on its own, as when its grant is lost,
	// keeping the incarnation's history; then a late close of the host
	// session's earlier incarnation lands, which must not forget it.
	identitybroker.CloseSessionWithReason(f.b, first.ID, identitybroker.ReasonSessionClosed)
	closeHost(t, f, openIncarnation)
	if n := identitybroker.PreviousReports(f.b, openHost); n != 1 {
		t.Fatalf("%d reports kept after the earlier incarnation's close, want the stand-in delegation's", n)
	}
	reopened, err := openInc(f, incRecreated, testOwner, userToken(t, testOwner))
	if err != nil {
		t.Fatal(err)
	}
	report(reopened)

	d := f.sink.Delegations()
	if len(d) != 2 {
		t.Fatalf("delegation records = %+v, want the first report and the report again", d)
	}
	again := d[1]
	if again.SessionID != reopened.ID || again.PreviousRecord != d[0].AuditID ||
		!again.StandInDelegatingRun || !d[0].StandInDelegatingRun {
		t.Fatalf("delegation reported again = %+v, want it marked as a stand-in and referring to %s", again, d[0].AuditID)
	}
	regs := f.sink.Registrations()
	if member := regs[len(regs)-1]; !member.StandInParent || member.PreviousRecord == "" {
		t.Fatalf("member registered again = %+v, want its stand-in parent mark and its earlier registration", member)
	}
	// Closing the incarnation itself, as its delete does, forgets the history.
	closeHost(t, f, incRecreated)
	if n := identitybroker.PreviousReports(f.b, openHost); n != 0 {
		t.Fatalf("%d reports kept after the incarnation's own close, want none", n)
	}
}
