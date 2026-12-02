package as1server

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// TestScheduleGrantDerivesRunGrants pins what the broker's scheduled runs
// rely on in ToolHive's child grants: a schedule grant, presented as a
// refresh token, is exchanged for a child that issues only ID-JAGs and ends
// at the schedule's horizon or AS-1's ID-JAG maximum, whichever is earlier,
// and that child issues ID-JAGs. A session's refresh token or a child is
// never a child's subject, and a schedule grant never an ID-JAG's, each
// refused with not_issuable, and a schedule grant is refused at the
// refresh-token grant. Revoking the schedule grant stops new children
// (revoked) and the ones it has (parent_revoked).
func TestScheduleGrantDerivesRunGrants(t *testing.T) {
	h := identityharness.New(t)
	f, signer, _ := startDelegateAS1(t, h, func(c *Config, d *DelegateClient) {
		withIDJAG(c, d)
		d.ScheduleGrantMaxLifetime = 3 * delegateMaxLifetime
	})
	c := delegateClient(t, f, signer)
	if err := f.server.UseCredentialVerifier(allowing(time.Now().Add(time.Hour))); err != nil {
		t.Fatalf("UseCredentialVerifier: %v", err)
	}

	schedule := func(t *testing.T, horizon time.Time) identitybroker.Token {
		t.Helper()
		res, err := c.Exchange(t.Context(), identitybroker.TokenExchange{
			SubjectToken: identitybroker.NewToken(f.signIn(t, testAudience).AccessToken),
			Grant: identitybroker.ExchangeGrant{
				Type: identitybroker.ExchangeGrantType, IssuableTokenTypes: []string{identitybroker.TokenTypeRefreshToken}, ExpiresAt: horizon,
			},
		})
		if err != nil {
			t.Fatalf("schedule grant Exchange: %v", err)
		}
		return res.RefreshToken
	}
	child := func(subject identitybroker.Token) (identitybroker.TokenExchangeResult, error) {
		return c.Exchange(t.Context(), identitybroker.TokenExchange{
			SubjectToken: subject, SubjectTokenType: identitybroker.TokenTypeRefreshToken, Grant: idjagGrant(),
		})
	}
	issue := func(subject identitybroker.Token) error {
		_, err := c.IssueIDJAG(t.Context(), identitybroker.IDJAGRequest{
			SubjectToken: subject, ActorToken: identitybroker.NewToken(actorToken(t)), Audience: testTargetIssuer, Resource: testTargetResource,
		})
		return err
	}

	for name, tc := range map[string]struct {
		horizon time.Duration
		capped  bool
	}{
		"ending at the horizon":        {horizon: delegateMaxLifetime / 2},
		"ending at the ID-JAG maximum": {horizon: 2 * delegateMaxLifetime, capped: true},
	} {
		t.Run(name, func(t *testing.T) {
			horizon := time.Now().Add(tc.horizon).Truncate(time.Second)
			sched := schedule(t, horizon)
			start := time.Now()
			res, err := child(sched)
			end := time.Now()
			if err != nil {
				t.Fatalf("child Exchange: %v", err)
			}
			if res.RefreshToken.IsZero() || res.IssuedTokenType != identitybroker.TokenTypeRefreshToken || len(res.Grants) != 1 ||
				!slices.Equal(res.Grants[0].IssuableTokenTypes, []string{identitybroker.TokenTypeIDJAG}) {
				t.Fatalf("child = %+v, want a refresh token issuing only ID-JAGs", res)
			}
			exp := res.Grants[0].ExpiresAt
			if tc.capped {
				if exp.Before(start.Add(delegateMaxLifetime).Truncate(time.Second)) || exp.After(end.Add(delegateMaxLifetime+time.Second)) {
					t.Fatalf("child expires %v, want AS-1's ID-JAG maximum from now", exp)
				}
			} else if !exp.Equal(horizon) {
				t.Fatalf("child expires %v, want the horizon %v", exp, horizon)
			}
			if err := issue(res.RefreshToken); err != nil {
				t.Fatalf("IssueIDJAG with the child: %v", err)
			}

			// A child is not a schedule grant, nor is a schedule grant a
			// grant that issues ID-JAGs.
			_, err = child(res.RefreshToken)
			wantNotIssuable(t, err)
			wantNotIssuable(t, issue(sched))

			if err := f.server.RevokeGrant(t.Context(), sched.Value()); err != nil {
				t.Fatalf("RevokeGrant: %v", err)
			}
			_, err = child(sched)
			wantRefusalReason(t, err, "revoked")
			wantRefusalReason(t, issue(res.RefreshToken), "parent_revoked")
		})
	}

	// A schedule setup's listing session asks for a child that ends when the
	// setup would lapse, well before the horizon.
	t.Run("a child with an expiry", func(t *testing.T) {
		sched := schedule(t, time.Now().Add(delegateMaxLifetime/2))
		lapse := time.Now().Add(time.Minute).Truncate(time.Second)
		grant := idjagGrant()
		grant.ExpiresAt = lapse
		res, err := c.Exchange(t.Context(), identitybroker.TokenExchange{
			SubjectToken: sched, SubjectTokenType: identitybroker.TokenTypeRefreshToken, Grant: grant,
		})
		if err != nil {
			t.Fatalf("child Exchange: %v", err)
		}
		if len(res.Grants) != 1 || !res.Grants[0].ExpiresAt.Equal(lapse) {
			t.Fatalf("child = %+v, want it to expire at %v", res, lapse)
		}
	})

	// A schedule grant is only ever exchanged for children: presented at the
	// refresh-token grant by the sign-in client, it is refused with
	// invalid_grant; the broker's own client may not use that grant at all,
	// and is refused with unauthorized_client before the grant is read.
	// Neither refusal revokes it.
	t.Run("at the refresh-token grant", func(t *testing.T) {
		sched := schedule(t, time.Now().Add(delegateMaxLifetime/2))
		if res := f.refresh(t, sched.Value(), testAudience); res.status != http.StatusBadRequest || res.Error != "invalid_grant" {
			t.Fatalf("the sign-in client's refresh: status %d, %q; want 400 invalid_grant", res.status, res.Error)
		}
		assertion, err := signer.ClientAssertion(f.server.Issuer(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		status, code, description := postTokenDescribed(t, f.server, url.Values{
			"grant_type":            {"refresh_token"},
			"refresh_token":         {sched.Value()},
			"client_assertion_type": {clientAssertionType},
			"client_assertion":      {assertion.Value()},
		})
		if status != http.StatusBadRequest || code != "unauthorized_client" {
			t.Fatalf("the broker's refresh: status %d, %q (%s); want 400 unauthorized_client", status, code, description)
		}
		if _, err := child(sched); err != nil {
			t.Fatalf("child Exchange after the refused refreshes: %v", err)
		}
	})

	t.Run("a session's refresh token", func(t *testing.T) {
		session, err := c.Exchange(t.Context(), identitybroker.TokenExchange{
			SubjectToken: identitybroker.NewToken(f.signIn(t, testAudience).AccessToken), Grant: idjagGrant(),
		})
		if err != nil {
			t.Fatalf("session-open Exchange: %v", err)
		}
		_, err = child(session.RefreshToken)
		wantNotIssuable(t, err)
	})
}

func wantNotIssuable(t *testing.T, err error) {
	t.Helper()
	wantRefusalReason(t, err, "not_issuable")
}

// wantRefusalReason fails t unless err is AS-1's invalid_request with reason.
func wantRefusalReason(t *testing.T, err error, reason string) {
	t.Helper()
	var refusal *identitybroker.ServerRefusal
	if !errors.As(err, &refusal) || refusal.Code != "invalid_request" || refusal.Reason != reason {
		t.Fatalf("error = %v, want invalid_request with %s", err, reason)
	}
}
