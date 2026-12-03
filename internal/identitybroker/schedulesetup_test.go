package identitybroker_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

const testSchedule = "sch-nightly-7"

// testDigest is testSchedule's digest as the tests set it up, and as its
// runs carry it.
var testDigest = identitybroker.ScheduleDigest{Version: "1", Value: "sha256-0f1e2d3c"}

// editedDigest is testSchedule's digest once edited since setup, under the
// same version.
var editedDigest = identitybroker.ScheduleDigest{Version: testDigest.Version, Value: "sha256-edited"}

// begin begins setting testSchedule up for user, with a fresh access token
// signed in as user and horizon.
func (f *openFixture) begin(t *testing.T, user string, horizon time.Time) (identitybroker.ScheduleSetup, error) {
	t.Helper()
	return f.beginWith(f.owner(user), f.token(t, user), horizon)
}

func (f *openFixture) beginWith(owner identitybroker.Owner, token identitybroker.Token, horizon time.Time) (identitybroker.ScheduleSetup, error) {
	return f.beginDigest(owner, token, horizon, testDigest)
}

func (f *openFixture) beginDigest(owner identitybroker.Owner, token identitybroker.Token, horizon time.Time, digest identitybroker.ScheduleDigest) (identitybroker.ScheduleSetup, error) {
	return f.b.BeginScheduleSetup(context.Background(), testWorkload, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: testSchedule, Owner: owner, AccessToken: token, Horizon: horizon, Definition: conformance.MainDefinition, Digest: digest,
	})
}

// listedTool is the tool the tests' setups list on each server, the one
// their calls name.
const listedTool = "pull_request_read"

// listedTools returns servers each listing listedTool.
func listedTools(servers ...string) map[string][]string {
	listed := map[string][]string{}
	for _, server := range servers {
		listed[server] = []string{listedTool}
	}
	return listed
}

// complete completes testSchedule's setup setupID for owner, with servers as
// the servers that listed real tools, each listing listedTool.
func (f *openFixture) complete(setupID string, owner identitybroker.Owner, servers ...string) (identitybroker.CompletedScheduleSetup, error) {
	return f.completeTools(setupID, owner, listedTools(servers...))
}

// completeTools completes testSchedule's setup setupID for owner, with listed
// as the tools each server listed.
func (f *openFixture) completeTools(setupID string, owner identitybroker.Owner, listed map[string][]string) (identitybroker.CompletedScheduleSetup, error) {
	return f.b.CompleteScheduleSetup(context.Background(), testWorkload, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: testSchedule, SetupID: setupID, Owner: owner, ListedTools: listed,
	})
}

func (f *openFixture) mustBegin(t *testing.T, user string) identitybroker.ScheduleSetup {
	t.Helper()
	setup, err := f.begin(t, user, f.clock.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	return setup
}

func (f *openFixture) schedule(t *testing.T) identitybroker.ScheduleStatus {
	t.Helper()
	status, err := f.b.FindSchedule(context.Background(), testWorkload, identitybroker.FindScheduleRequest{ScheduleID: testSchedule})
	if err != nil {
		t.Fatalf("FindSchedule: %v", err)
	}
	return status
}

// revoke revokes testSchedule's grants, as when it changes, or as when it is
// deleted when deleted.
func (f *openFixture) revoke(t *testing.T, deleted bool) {
	t.Helper()
	if err := f.b.RevokeSchedule(context.Background(), testWorkload, identitybroker.RevokeScheduleRequest{ScheduleID: testSchedule, Deleted: deleted}); err != nil {
		t.Fatalf("RevokeSchedule: %v", err)
	}
}

// wantNothingHeld fails t unless the broker holds nothing for testSchedule.
func wantNothingHeld(t *testing.T, f *openFixture) {
	t.Helper()
	if s := f.schedule(t); s.Owner != (identitybroker.Owner{}) || s.Ended != "" || s.Revoked || s.Grant != nil || s.Pending != nil {
		t.Fatalf("schedule = %+v, want nothing held", s)
	}
}

// TestScheduleSetupConvertsTheTokenIntoAScheduleGrant: setup converts a fresh
// access token at the real AS-1 into a grant that issues refresh tokens,
// held as a pending setup, with the horizon AS-1 granted: the one asked for,
// or AS-1's maximum for schedule grants when that is earlier.
func TestScheduleSetupConvertsTheTokenIntoAScheduleGrant(t *testing.T) {
	for name, tc := range map[string]struct {
		ask    time.Duration
		capped bool
	}{
		"past AS-1's maximum": {ask: 10 * as1servertest.ScheduleGrantMaxLifetime, capped: true},
		"within it":           {ask: as1servertest.ScheduleGrantMaxLifetime / 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpenFixture(t)
			token := f.token(t, identityharness.Alice)
			before := time.Now()
			requested := before.Add(tc.ask)
			setup, err := f.beginWith(f.owner(identityharness.Alice), token, requested)
			after := time.Now()
			if err != nil {
				t.Fatalf("BeginScheduleSetup: %v", err)
			}
			want := requested.Truncate(time.Second)
			if tc.capped {
				// AS-1 dates the cap from wall time during the exchange, in
				// whole seconds.
				earliest, latest := before.Add(as1servertest.ScheduleGrantMaxLifetime).Truncate(time.Second), after.Add(as1servertest.ScheduleGrantMaxLifetime)
				if setup.Horizon.Before(earliest) || setup.Horizon.After(latest) {
					t.Fatalf("horizon %v, want AS-1's maximum %v after the exchange", setup.Horizon, as1servertest.ScheduleGrantMaxLifetime)
				}
			} else if !setup.Horizon.Equal(want) {
				t.Fatalf("horizon %v, want the requested %v", setup.Horizon, want)
			}
			if !strings.HasPrefix(setup.SetupID, "su_") || setup.ScheduleID != testSchedule || setup.Renewal ||
				setup.Definition != conformance.MainDefinition || setup.ExpiresAt.Sub(f.clock.Now()) > identitybroker.PendingSetupLifetime {
				t.Fatalf("setup = %+v, want a new pending setup of the built-in main", setup)
			}
			if f.as1.Faults.Conversions() != 1 {
				t.Fatalf("AS-1 converted %d tokens, want 1", f.as1.Faults.Conversions())
			}
			stored, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
			if stored != (identitybroker.ScheduleGrant{}) {
				t.Fatalf("stored grant = %+v, want none before setup completes", stored)
			}
			if pending.RefreshToken.IsZero() || pending.SourceJTI != jti(t, token) || pending.User.Owner != f.owner(identityharness.Alice) || !pending.Horizon.Equal(setup.Horizon) {
				t.Fatalf("pending grant = %+v, want Alice's grant from the converted token", pending)
			}
			status := f.schedule(t)
			if status.Owner != f.owner(identityharness.Alice) || status.Grant != nil || status.Ended != "" || status.Pending == nil || *status.Pending != setup {
				t.Fatalf("schedule = %+v, want Alice's pending setup %+v and no grant", status, setup)
			}
		})
	}
}

// TestScheduleSetupRefusesBeforeCallingAS1: the broker's own checks refuse a
// setup without spending its token.
func TestScheduleSetupRefusesBeforeCallingAS1(t *testing.T) {
	f := newOpenFixture(t)
	f.mustBegin(t, identityharness.Alice)
	alice, bob := f.owner(identityharness.Alice), f.owner(identityharness.Bob)
	for name, tc := range map[string]struct {
		owner      identitybroker.Owner
		user       string
		horizon    time.Duration
		definition identitybroker.DefinitionRef
		code       identitybroker.Code
		reason     identitybroker.Reason
	}{
		// mecak8s paired Alice's token with Bob's schedule.
		"another user's token": {owner: bob, user: identityharness.Alice, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonOwnerMismatch},
		// The schedule is recorded for Alice.
		"another owner's schedule":    {owner: bob, user: identityharness.Bob, code: identitybroker.CodePermissionDenied, reason: identitybroker.ReasonSessionOwned},
		"a horizon not in the future": {owner: alice, user: identityharness.Alice, horizon: -time.Second, code: identitybroker.CodeInvalidArgument},
		// Every run's open would count it as passed (pastHorizon).
		"a horizon within the clock skew": {owner: alice, user: identityharness.Alice, horizon: identitybroker.ClockSkew, code: identitybroker.CodeInvalidArgument},
		"a definition not loaded": {
			owner: alice, user: identityharness.Alice, code: identitybroker.CodePermissionDenied,
			definition: identitybroker.DefinitionRef{Source: identitybroker.SourceSystem, Name: identitybroker.BuiltinMain, Revision: "v0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			token := f.token(t, tc.user)
			before := f.called()
			horizon := tc.horizon
			if horizon == 0 {
				horizon = time.Hour
			}
			definition := tc.definition
			if definition == (identitybroker.DefinitionRef{}) {
				definition = conformance.MainDefinition
			}
			_, err := f.b.BeginScheduleSetup(context.Background(), testWorkload, identitybroker.BeginScheduleSetupRequest{
				ScheduleID: testSchedule, Owner: tc.owner, AccessToken: token, Horizon: f.clock.Now().Add(horizon), Definition: definition, Digest: testDigest,
			})
			wantError(t, err, tc.code, tc.reason, token)
			if f.called() != before {
				t.Fatalf("AS-1 saw %+v, want %+v: the setup reached AS-1", f.called(), before)
			}
		})
	}
	if s := f.schedule(t); s.Owner != alice || s.Pending == nil {
		t.Fatalf("schedule = %+v, want Alice's setup left pending", s)
	}
	// Just past the clock skew, the setup reaches AS-1.
	if _, err := f.begin(t, identityharness.Alice, f.clock.Now().Add(identitybroker.ClockSkew+2*time.Second)); err != nil {
		t.Fatalf("BeginScheduleSetup with a horizon past the clock skew: %v", err)
	}
}

// TestScheduleSetupMapsAS1TokenUsed: AS-1's token_used refusal tells the
// client to set the schedule up again, as the broker's own refusal does.
func TestScheduleSetupMapsAS1TokenUsed(t *testing.T) {
	f := newOpenFixture(t)
	token := f.token(t, identityharness.Alice)
	f.as1.Faults.FailNextExchange(as1servertest.Fault{Error: "invalid_request", Reason: "token_used"})
	_, err := f.beginWith(f.owner(identityharness.Alice), token, f.clock.Now().Add(time.Hour))
	wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonTokenUsed, token)
	wantDetail(t, err, "set the schedule up again")
}

// TestScheduleSetupPresentsATokenOnce: while AS-1 converts a setup's token,
// a concurrent setup with it, of the same schedule or another, is refused
// with token_used without reaching AS-1; a token AS-1 refused without
// converting it can be presented again.
func TestScheduleSetupPresentsATokenOnce(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		for name, schedule := range map[string]string{"the same schedule": testSchedule, "another schedule": "sch-other"} {
			t.Run(name, func(t *testing.T) {
				f := newOpenFixture(t)
				alice := f.owner(identityharness.Alice)
				token := f.token(t, identityharness.Alice)
				gate := f.gate(t, holding(token))
				done := make(chan error, 1)
				go func() {
					_, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
					done <- err
				}()
				receive(t, gate.entered)
				// Bounded, so a second exchange the gate holds fails the
				// test rather than hanging it.
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err := f.b.BeginScheduleSetup(ctx, testWorkload, identitybroker.BeginScheduleSetupRequest{
					ScheduleID: schedule, Owner: alice, AccessToken: token, Horizon: f.clock.Now().Add(time.Hour), Definition: conformance.MainDefinition, Digest: testDigest,
				})
				wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonTokenUsed, token)
				gate.release <- struct{}{}
				if err := receive(t, done); err != nil {
					t.Fatalf("BeginScheduleSetup: %v", err)
				}
				if n := len(gate.exchanges()); n != 1 {
					t.Fatalf("AS-1 was sent %d exchanges, want 1", n)
				}
			})
		}
	})
	t.Run("refused without converting", func(t *testing.T) {
		f := newOpenFixture(t)
		alice := f.owner(identityharness.Alice)
		token := f.token(t, identityharness.Alice)
		f.as1.Faults.FailNextExchange(as1servertest.Fault{Status: 503})
		_, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
		wantError(t, err, identitybroker.CodeUnavailable, "", token)
		if _, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour)); err != nil {
			t.Fatalf("BeginScheduleSetup again: %v", err)
		}
	})
}

// TestScheduleSetupNeverPresentsAConvertedTokenAgain: a token already
// converted, by a setup or a session open, is refused with token_used
// without reaching AS-1.
func TestScheduleSetupNeverPresentsAConvertedTokenAgain(t *testing.T) {
	f := newOpenFixture(t)
	alice := f.owner(identityharness.Alice)
	setupToken := f.token(t, identityharness.Alice)
	if _, err := f.beginWith(alice, setupToken, f.clock.Now().Add(time.Hour)); err != nil {
		t.Fatalf("BeginScheduleSetup: %v", err)
	}
	openToken := f.token(t, identityharness.Alice)
	if _, err := f.open(openHost, alice, openToken); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	for name, token := range map[string]identitybroker.Token{"a setup's": setupToken, "a session open's": openToken} {
		before := f.called()
		_, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
		wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonTokenUsed, token)
		if f.called() != before {
			t.Fatalf("%s token: AS-1 saw %+v, want %+v", name, f.called(), before)
		}
	}
}

// TestScheduleSetupRefusesAMismatchedEcho: AS-1 converts the token, and its
// echoed grant is not the one asked for, so the broker keeps nothing and
// remembers the token as spent.
func TestScheduleSetupRefusesAMismatchedEcho(t *testing.T) {
	f := newOpenFixture(t)
	alice := f.owner(identityharness.Alice)
	token := f.token(t, identityharness.Alice)
	// A grant that issues ID-JAGs, not refresh tokens.
	f.as1.Faults.ReplaceNextExchangeEcho(idjagEcho(f.clock.Now().Add(time.Hour)))
	_, err := f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
	wantError(t, err, identitybroker.CodeInternal, "", token)
	if f.as1.Faults.Conversions() != 1 {
		t.Fatalf("AS-1 converted %d tokens, want 1", f.as1.Faults.Conversions())
	}
	wantNothingHeld(t, f)
	_, err = f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
	wantError(t, err, identitybroker.CodeUnauthenticated, identitybroker.ReasonTokenUsed, token)
}

// TestScheduleRenewalKeepsTheStoredGrant: a renewal begun on a schedule with
// a stored grant is held beside it, and runs keep using the stored grant
// until the renewal completes, or after it is cancelled or lapses.
func TestScheduleRenewalKeepsTheStoredGrant(t *testing.T) {
	f := newOpenFixture(t)
	setupRecord := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour)).Record
	stored, _ := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)

	renewal := f.mustBegin(t, identityharness.Alice)
	if !renewal.Renewal {
		t.Fatalf("setup = %+v, want a renewal", renewal)
	}
	again, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule)
	if again != stored || pending.RefreshToken.IsZero() || pending.SourceJTI == stored.SourceJTI {
		t.Fatalf("stored grant %+v and pending %+v, want the first grant still stored beside a new one", again, pending)
	}
	status := f.schedule(t)
	if status.Grant == nil || status.Grant.Record != setupRecord || !status.Grant.Horizon.Equal(stored.Horizon) || status.Pending == nil || *status.Pending != renewal {
		t.Fatalf("schedule = %+v, want the stored grant and the renewal pending", status)
	}

	// A later renewal replaces the pending one; cancelling the replaced one
	// changes nothing.
	latest := f.mustBegin(t, identityharness.Alice)
	cancel := func(id string) {
		t.Helper()
		if err := f.b.CancelScheduleSetup(context.Background(), testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: id}); err != nil {
			t.Fatalf("CancelScheduleSetup: %v", err)
		}
	}
	cancel(renewal.SetupID)
	if s := f.schedule(t); s.Pending == nil || s.Pending.SetupID != latest.SetupID {
		t.Fatalf("schedule = %+v, want the latest renewal pending", s)
	}
	cancel(latest.SetupID)
	if s := f.schedule(t); s.Pending != nil || s.Grant == nil || s.Owner != f.owner(identityharness.Alice) {
		t.Fatalf("schedule after the cancel = %+v, want only the stored grant", s)
	}

	// A renewal that lapses leaves the stored grant too.
	f.mustBegin(t, identityharness.Alice)
	f.clock.Set(f.clock.Now().Add(identitybroker.PendingSetupLifetime))
	if s := f.schedule(t); s.Pending != nil || s.Grant == nil {
		t.Fatalf("schedule once the renewal lapsed = %+v, want only the stored grant", s)
	}
}

// TestSchedulePendingSetupLapses: a setup not completed within its lifetime
// is dropped, and the schedule, holding nothing, has no owner, so another
// user can set it up.
func TestSchedulePendingSetupLapses(t *testing.T) {
	f := newOpenFixture(t)
	setup := f.mustBegin(t, identityharness.Alice)
	f.clock.Set(setup.ExpiresAt.Add(-time.Second))
	if s := f.schedule(t); s.Pending == nil {
		t.Fatalf("schedule before the setup lapses = %+v, want it pending", s)
	}
	f.clock.Set(setup.ExpiresAt)
	wantNothingHeld(t, f)
	f.clock.Reset()
	f.mustBegin(t, identityharness.Bob)
}

// TestRevokeScheduleLeavesTheEndedMarker: a deleted schedule drops its
// grants and refuses setup with schedule_ended, without calling AS-1, until
// the marker lapses; a revocation without a deletion keeps the owner, so
// another owner's setup is refused, and lets the owner set it up again, which
// clears its revoked marker once the setup completes.
func TestRevokeScheduleLeavesTheEndedMarker(t *testing.T) {
	setUp := func(t *testing.T, f *openFixture) {
		t.Helper()
		f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
		f.mustBegin(t, identityharness.Alice)
	}

	t.Run("deleted", func(t *testing.T) {
		f := newOpenFixture(t)
		setUp(t, f)
		f.revoke(t, true)
		deletedAt := f.clock.Now()
		if s := f.schedule(t); s.Ended != identitybroker.ReasonScheduleEnded || s.Owner != f.owner(identityharness.Alice) || s.Grant != nil || s.Pending != nil {
			t.Fatalf("schedule = %+v, want Alice's schedule ended, holding nothing", s)
		}
		if stored, pending := identitybroker.ScheduleGrants(f.b, testWorkload, testSchedule); !stored.RefreshToken.IsZero() || !pending.RefreshToken.IsZero() {
			t.Fatal("the broker still holds a grant of the deleted schedule")
		}
		token := f.token(t, identityharness.Alice)
		before := f.called()
		_, err := f.beginWith(f.owner(identityharness.Alice), token, f.clock.Now().Add(time.Hour))
		wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonScheduleEnded, token)
		if f.called() != before {
			t.Fatalf("AS-1 saw %+v, want %+v", f.called(), before)
		}
		// Deleting it again later keeps the first marker, which lapses an
		// ended lifetime after the first deletion.
		f.clock.Set(deletedAt.Add(identitybroker.ScheduleEndedLifetime / 2))
		f.revoke(t, true)
		f.clock.Set(deletedAt.Add(identitybroker.ScheduleEndedLifetime))
		wantNothingHeld(t, f)
	})
	t.Run("not deleted", func(t *testing.T) {
		f := newOpenFixture(t)
		setUp(t, f)
		f.revoke(t, false)
		alice := f.owner(identityharness.Alice)
		if s := f.schedule(t); !s.Revoked || s.Owner != alice || s.Ended != "" || s.Grant != nil || s.Pending != nil {
			t.Fatalf("schedule = %+v, want Alice's schedule revoked, holding nothing", s)
		}
		_, err := f.begin(t, identityharness.Bob, f.clock.Now().Add(time.Hour))
		wantError(t, err, identitybroker.CodePermissionDenied, identitybroker.ReasonSessionOwned)
		setup := f.mustBegin(t, identityharness.Alice)
		if s := f.schedule(t); !s.Revoked {
			t.Fatalf("schedule = %+v, want it still revoked while the setup is pending", s)
		}
		if _, err := f.complete(setup.SetupID, alice, "github"); err != nil {
			t.Fatalf("CompleteScheduleSetup: %v", err)
		}
		if s := f.schedule(t); s.Revoked || s.Grant == nil {
			t.Fatalf("schedule = %+v, want its new grant and no revoked marker", s)
		}
	})
	t.Run("deleted once revoked", func(t *testing.T) {
		f := newOpenFixture(t)
		setUp(t, f)
		f.revoke(t, false)
		f.revoke(t, true)
		if s := f.schedule(t); s.Revoked || s.Ended != identitybroker.ReasonScheduleEnded {
			t.Fatalf("schedule = %+v, want it ended, not revoked", s)
		}
		// The ended marker lapses, and with it everything the broker held.
		f.clock.Set(f.clock.Now().Add(identitybroker.ScheduleEndedLifetime))
		wantNothingHeld(t, f)
	})
	t.Run("never set up", func(t *testing.T) {
		f := newOpenFixture(t)
		f.revoke(t, true)
		if s := f.schedule(t); s.Ended != identitybroker.ReasonScheduleEnded || s.Owner != (identitybroker.Owner{}) {
			t.Fatalf("schedule = %+v, want it ended with no owner", s)
		}
	})
}

// gatedAS1 is an AuthServer that sends each exchange to the real AS-1,
// holding the ones hold picks until release, so a test can act while one is
// in flight. It keeps every exchange it is sent.
type gatedAS1 struct {
	next             identitybroker.AuthServer
	hold             func(identitybroker.TokenExchange) bool
	entered, release chan struct{}

	mu   sync.Mutex
	sent []identitybroker.TokenExchange
}

// gate has f's broker send its exchanges to f's AS-1 through a gatedAS1
// holding the ones hold picks, and returns it. Call it before f's broker is
// used.
func (f *openFixture) gate(t *testing.T, hold func(identitybroker.TokenExchange) bool) *gatedAS1 {
	t.Helper()
	g := &gatedAS1{next: f.as1.Client(t), hold: hold, entered: make(chan struct{}, 1), release: make(chan struct{}, 1)}
	identitybroker.WithAuthServer(g)(f.b)
	return g
}

func (a *gatedAS1) Exchange(ctx context.Context, req identitybroker.TokenExchange) (identitybroker.TokenExchangeResult, error) {
	a.mu.Lock()
	a.sent = append(a.sent, req)
	a.mu.Unlock()
	if a.hold(req) {
		a.entered <- struct{}{}
		select {
		case <-a.release:
		case <-ctx.Done():
			return identitybroker.TokenExchangeResult{}, ctx.Err()
		}
	}
	return a.next.Exchange(ctx, req)
}

// exchanges returns the exchanges a was sent, oldest first.
func (a *gatedAS1) exchanges() []identitybroker.TokenExchange {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sent)
}

// holding returns a hold for a gatedAS1 that holds the exchanges of token.
func holding(token identitybroker.Token) func(identitybroker.TokenExchange) bool {
	return func(req identitybroker.TokenExchange) bool { return req.SubjectToken == token }
}

// TestScheduleChangedDuringSetupIsRefusedAtItsFirstRun: a schedule edited
// while AS-1 converts a setup's token is set up with the digest the setup
// began with, so its first run, whose digest is the edited schedule's, is
// refused with setup_required before AS-1 is called, whether or not the
// schedule held a grant; setting it up again with the edited digest lets
// its runs open.
func TestScheduleChangedDuringSetupIsRefusedAtItsFirstRun(t *testing.T) {
	for name, setUp := range map[string]bool{"never set up": false, "set up": true} {
		t.Run(name, func(t *testing.T) {
			f := newOpenFixture(t)
			alice := f.owner(identityharness.Alice)
			token := f.token(t, identityharness.Alice)
			gate := f.gate(t, holding(token))
			if setUp {
				f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
			}

			done := make(chan error, 1)
			var setup identitybroker.ScheduleSetup
			go func() {
				var err error
				setup, err = f.beginWith(alice, token, f.clock.Now().Add(time.Hour))
				done <- err
			}()
			receive(t, gate.entered)
			// mecak8s edits the schedule: the broker sees nothing of it.
			gate.release <- struct{}{}
			if err := receive(t, done); err != nil {
				t.Fatalf("BeginScheduleSetup: %v", err)
			}
			if _, err := f.complete(setup.SetupID, alice, "github"); err != nil {
				t.Fatalf("CompleteScheduleSetup: %v", err)
			}

			before := f.called()
			_, err := openRunDigest(f.b, testSchedule, alice, editedDigest)
			wantError(t, err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSetupRequired)
			if f.called() != before {
				t.Fatalf("AS-1 saw %+v, want %+v", f.called(), before)
			}

			again, err := f.beginDigest(alice, f.token(t, identityharness.Alice), f.clock.Now().Add(time.Hour), editedDigest)
			if err != nil {
				t.Fatalf("BeginScheduleSetup: %v", err)
			}
			if _, err := f.complete(again.SetupID, alice, "github"); err != nil {
				t.Fatalf("CompleteScheduleSetup: %v", err)
			}
			if s, err := openRunDigest(f.b, testSchedule, alice, editedDigest); err != nil || !s.HoldsRefreshToken {
				t.Fatalf("OpenSession = %+v, %v; want the run of the schedule set up again", s, err)
			}
		})
	}
}

// TestScheduleSetupRecheckedAfterAS1: a schedule deleted, or set up by
// another owner, while AS-1 converts a setup's token refuses that setup as
// the broker's own checks would have before calling AS-1, and leaves the
// schedule as the change made it.
func TestScheduleSetupRecheckedAfterAS1(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, f *openFixture)
		code   identitybroker.Code
		reason identitybroker.Reason
	}{
		"deleted": {
			change: func(t *testing.T, f *openFixture) { f.revoke(t, true) },
			code:   identitybroker.CodeFailedPrecondition, reason: identitybroker.ReasonScheduleEnded,
		},
		"set up by another owner": {
			change: func(t *testing.T, f *openFixture) { f.mustBegin(t, identityharness.Bob) },
			code:   identitybroker.CodePermissionDenied, reason: identitybroker.ReasonSessionOwned,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOpenFixture(t)
			token := f.token(t, identityharness.Alice)
			gate := f.gate(t, holding(token))
			done := make(chan error, 1)
			go func() {
				_, err := f.beginWith(f.owner(identityharness.Alice), token, f.clock.Now().Add(time.Hour))
				done <- err
			}()
			receive(t, gate.entered)
			tc.change(t, f)
			before := f.schedule(t)
			gate.release <- struct{}{}
			wantError(t, receive(t, done), tc.code, tc.reason, token)
			if s := f.schedule(t); s.Owner != before.Owner || s.Ended != before.Ended || s.Grant != nil || !samePending(s.Pending, before.Pending) {
				t.Fatalf("schedule = %+v, want it as the change left it, %+v", s, before)
			}
		})
	}
}

// samePending reports whether a and b are the same pending setup, or both
// none.
func samePending(a, b *identitybroker.ScheduleSetup) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// TestScheduleSetupDoesNotRelyOnStoreIdentity: setup completes, cancels, and
// lapses with a store that hands out copies of what it holds.
func TestScheduleSetupDoesNotRelyOnStoreIdentity(t *testing.T) {
	f := newOpenFixture(t)
	identitybroker.UseCopyingSchedules(f.b)
	alice := f.owner(identityharness.Alice)

	done := f.setUp(t, identityharness.Alice, f.clock.Now().Add(time.Hour))
	if s := f.schedule(t); s.Grant == nil || s.Grant.Record != done.Record || s.Pending != nil {
		t.Fatalf("schedule = %+v, want the setup stored", s)
	}
	renewal := f.mustBegin(t, identityharness.Alice)
	if err := f.b.CancelScheduleSetup(context.Background(), testWorkload, identitybroker.CancelScheduleSetupRequest{ScheduleID: testSchedule, SetupID: renewal.SetupID}); err != nil {
		t.Fatalf("CancelScheduleSetup: %v", err)
	}
	if s := f.schedule(t); s.Pending != nil {
		t.Fatalf("schedule = %+v, want the renewal cancelled", s)
	}
	renewal = f.mustBegin(t, identityharness.Alice)
	if _, err := f.complete(renewal.SetupID, alice, "github", "calendar"); err != nil {
		t.Fatalf("CompleteScheduleSetup: %v", err)
	}
	f.mustBegin(t, identityharness.Alice)
	f.clock.Set(f.clock.Now().Add(identitybroker.PendingSetupLifetime))
	if s := f.schedule(t); s.Pending != nil || s.Grant == nil {
		t.Fatalf("schedule once the renewal lapsed = %+v, want only the stored grant", s)
	}
}

// TestSchedulesBelongToTheirWorkload: another workload finds nothing for a
// schedule ID one workload set up, and its revocation leaves it alone.
func TestSchedulesBelongToTheirWorkload(t *testing.T) {
	f := newOpenFixture(t)
	f.mustBegin(t, identityharness.Alice)
	other := identitybroker.Workload{Name: testWorkload.Name, Verified: true}
	status, err := f.b.FindSchedule(context.Background(), other, identitybroker.FindScheduleRequest{ScheduleID: testSchedule})
	if err != nil || status.Pending != nil || status.Owner != (identitybroker.Owner{}) {
		t.Fatalf("another workload's FindSchedule = %+v, %v; want nothing", status, err)
	}
	if err := f.b.RevokeSchedule(context.Background(), other, identitybroker.RevokeScheduleRequest{ScheduleID: testSchedule, Deleted: true}); err != nil {
		t.Fatalf("RevokeSchedule: %v", err)
	}
	if s := f.schedule(t); s.Pending == nil || s.Ended != "" {
		t.Fatalf("schedule = %+v, want it still pending", s)
	}
}

// TestScheduleSetupNeedsAnAuthServer: a broker that converts no access
// tokens cannot set a schedule up.
func TestScheduleSetupNeedsAnAuthServer(t *testing.T) {
	b := newBroker(t)
	_, err := b.BeginScheduleSetup(context.Background(), testWorkload, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: testSchedule, Owner: testOwner, AccessToken: identitybroker.NewToken("token"),
		Horizon: time.Now().Add(time.Hour), Definition: conformance.MainDefinition, Digest: testDigest,
	})
	wantError(t, err, identitybroker.CodeInternal, "")
}

// TestScheduleSetupRefusedWithoutScheduleGrants: a broker whose AS-1 issues
// no schedule grants refuses every setup with FailedPrecondition before AS-1
// is called, so the token is not spent.
func TestScheduleSetupRefusedWithoutScheduleGrants(t *testing.T) {
	f := startOpenFixture(t, nil, identitybroker.ClockSkew, identitybroker.WithoutScheduleGrants())
	token := f.token(t, identityharness.Alice)
	before := f.called()
	_, err := f.beginWith(f.owner(identityharness.Alice), token, f.clock.Now().Add(time.Hour))
	wantError(t, err, identitybroker.CodeFailedPrecondition, "", token)
	if f.called() != before {
		t.Fatalf("AS-1 saw %+v, want %+v: the setup reached AS-1", f.called(), before)
	}
	wantNothingHeld(t, f)
}
