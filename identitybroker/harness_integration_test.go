package identitybroker_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/adapter/as1server"
	"github.com/stacklok/mecatl/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/identitybroker/adapter/authserverclient"
	"github.com/stacklok/mecatl/identitybroker/adapter/inprocesshttp"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

// The tests on a harnessFixture authorize calls against the real AS-1,
// through the real authserverclient adapter, and redeem at a fake AS-2's
// token endpoint, with a FaultTransport in front of each. They read the
// broker's private state, so they stay in its module; the tests against the
// real ToolHive AS-2 and vMCP, which only the root module can start, are in
// internal/identitybrokerintegration, on a fixture of the same shape.

// testTrustDomain is newBroker's agent trust domain, act.iss in the ID-JAGs
// AS-1 issues for its agents.
const testTrustDomain = "agents.example.com"

// fakeAS2TokenEndpoint is the fake AS-2's token endpoint, under as2Issuer.
const fakeAS2TokenEndpoint = as2Issuer + "/token"

// harnessFixture is a broker whose gateway routes "github", exchanging at
// AS-1, whose upstream is the identity harness's IdP, and redeeming at a fake
// AS-2 (fakeAS2Token), with Alice's session open on openHost and its main
// agent registered.
type harnessFixture struct {
	h *identityharness.Harness
	// as1Server is AS-1, for revoking grants in it.
	as1Server *as1server.Server
	b         *identitybroker.Broker
	rec       *decisionRecorder
	// as1 and as2 are the fault transports in front of each server's token
	// endpoint.
	as1, as2 *identityharness.FaultTransport
	// subjects are Alice's and Bob's AS-1 subjects; accessToken returns a
	// fresh AS-1 access token for a user.
	subjects    map[string]string
	accessToken func(user string) string

	s    identitybroker.Session
	cred identitybroker.Token
}

func newHarnessFixture(t *testing.T) *harnessFixture {
	t.Helper()
	return newHarnessFixtureWith(t, harnessOptions{})
}

// harnessOptions vary a harnessFixture's gateway: servers are further
// servers it routes, besides "github".
type harnessOptions struct {
	servers []string
}

func newHarnessFixtureWith(t *testing.T, opts harnessOptions) *harnessFixture {
	t.Helper()
	h := identityharness.New(t)
	a := as1servertest.Start(t, h, as1servertest.IssueIDJAGs(testTrustDomain, as2Issuer, as2Resource))
	// Alice and Bob sign in at AS-1 first, so tests can check the ID-JAGs'
	// subjects.
	accessToken := func(user string) string { return a.SignIn(t, as1servertest.SignIn{User: user}).Value() }
	subjectOf := map[string]string{}
	for _, user := range []string{identityharness.Alice, identityharness.Bob} {
		subjectOf[user] = as1servertest.Subject(t, identitybroker.NewToken(accessToken(user)))
	}

	as1HTTP := a.HTTPClient()
	as1Faults := identityharness.NewFaultTransport(as1HTTP.Transport, a.Server.TokenEndpoint())
	as1HTTP.Transport = as1Faults
	as1, err := authserverclient.New(authserverclient.Config{
		Issuer: a.Issuer(), TokenEndpoint: a.Server.TokenEndpoint(), Assertions: a.Signer, HTTPClient: as1HTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	as2HTTP := inprocesshttp.NewClient(http.HandlerFunc(fakeAS2Token), func(*url.URL) error { return nil })
	as2Faults := identityharness.NewFaultTransport(as2HTTP.Transport, fakeAS2TokenEndpoint)
	as2HTTP.Transport = as2Faults
	as2Client, err := authserverclient.New(authserverclient.Config{
		Issuer: as2Issuer, TokenEndpoint: fakeAS2TokenEndpoint, Assertions: a.Signer, HTTPClient: as2HTTP,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := newDecisionRecorder()
	b := newBroker(t,
		identitybroker.WithAuthServer(as1),
		identitybroker.WithIDJAGIssuer(as1),
		identitybroker.WithRecorder(rec),
		identitybroker.WithGateway(identitybroker.Gateway{
			Issuer: as2Issuer, Resource: as2Resource,
			Servers: append([]string{"github"}, opts.servers...),
			AS2:     identitybroker.GatewayAS2{Issuer: as2Issuer, Resource: as2Resource, AuthServer: as2Client},
		}))
	rec.b = b
	if err := a.Server.UseCredentialVerifier(b); err != nil {
		t.Fatal(err)
	}
	f := &harnessFixture{
		h: h, as1Server: a.Server, b: b, rec: rec, as1: as1Faults, as2: as2Faults,
		subjects: subjectOf, accessToken: accessToken,
	}
	f.s, f.cred = f.open(t, openHost, identityharness.Alice)
	return f
}

// fakeAS2Token is the fake AS-2's token endpoint. It redeems an ID-JAG,
// without checking its signature or the client assertion, for a gateway
// token naming the ID-JAG's subject that expires with the ID-JAG on the wall
// clock, as AS-2 caps a gateway token at its ID-JAG, and returns the call
// entry signed into the ID-JAG as authorization_details, as AS-2 does. What
// the real AS-2 checks is tested against it in
// internal/identitybrokerintegration.
func fakeAS2Token(w http.ResponseWriter, r *http.Request) {
	refuse := func(code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		refuse("unsupported_grant_type")
		return
	}
	var claims map[string]json.RawMessage
	parts := strings.Split(r.PostForm.Get("assertion"), ".")
	if len(parts) != 3 {
		refuse("invalid_grant")
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var exp int64
	if err != nil || json.Unmarshal(payload, &claims) != nil || json.Unmarshal(claims["exp"], &exp) != nil || exp == 0 {
		refuse("invalid_grant")
		return
	}
	token := jwtShaped(map[string]any{"alg": "ES256", "typ": "at+jwt"}, map[string]any{
		"iss": as2Issuer, "aud": as2Resource, "jti": "gw-" + rand.Text(), "exp": exp, "sub": claims["sub"],
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": token.Value(), "token_type": "Bearer",
		"expires_in":            max(int64(time.Until(time.Unix(exp, 0)).Seconds()), 1),
		"authorization_details": claims["authorization_details"],
	})
}

func (f *harnessFixture) owner(user string) identitybroker.Owner {
	return identitybroker.Owner{Issuer: f.h.IdP.Issuer(), Subject: user}
}

// openToken opens, or reopens, host for user with a fresh AS-1 access token.
// Each host gets its own incarnation, so main agents of two hosts differ.
func (f *harnessFixture) openToken(host, user string) (identitybroker.Session, error) {
	incarnation := openIncarnation
	if host != openHost {
		incarnation = "inc_bbcdefghijklmnopqrstuvwxya"
	}
	return f.b.OpenSession(context.Background(), testWorkload, identitybroker.OpenSessionRequest{
		HostSessionID: host, Incarnation: incarnation, Owner: f.owner(user),
		AccessToken: identitybroker.NewToken(f.accessToken(user)),
	})
}

// open opens host for user holding a grant and registers its main agent.
func (f *harnessFixture) open(t *testing.T, host, user string) (identitybroker.Session, identitybroker.Token) {
	t.Helper()
	s, err := f.openToken(host, user)
	if err != nil || !s.HoldsRefreshToken {
		t.Fatalf("OpenSession = %+v, %v; want a session holding a grant", s, err)
	}
	reg, err := f.b.RegisterAgent(context.Background(), testWorkload, mainAgent(s))
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	return s, reg.Credential
}

// ownerCall is callRequest in s, reporting s's owner as the run owner, as
// mecak8s does while a session has one owner.
func ownerCall(s identitybroker.Session, credential identitybroker.Token) identitybroker.AuthorizeCallRequest {
	req := callRequest(s.ID, credential)
	req.RunOwner = s.Owner
	return req
}

func (f *harnessFixture) authorize(req identitybroker.AuthorizeCallRequest) (identitybroker.Authorization, error) {
	return f.b.AuthorizeCall(context.Background(), testWorkload, req)
}

func (f *harnessFixture) closeSession(id string) error {
	return f.b.CloseSession(context.Background(), testWorkload, identitybroker.CloseSessionRequest{SessionID: id, Reason: identitybroker.ReasonSessionClosed})
}

// wantCounts fails t unless the broker sent exchanges ID-JAG exchanges to
// AS-1 and redemptions redemptions to AS-2.
func (f *harnessFixture) wantCounts(t *testing.T, exchanges, redemptions int) {
	t.Helper()
	if got, gotR := f.as1.Count(identityharness.KindIDJAG), f.as2.Count(identityharness.KindRedemption); got != exchanges || gotR != redemptions {
		t.Fatalf("sent %d ID-JAG exchanges and %d redemptions, want %d and %d", got, gotR, exchanges, redemptions)
	}
}

// issued returns the claims of the ID-JAGs AS-1 answered the broker with,
// lost answers included, oldest first.
func (f *harnessFixture) issued(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range f.as1.Requests() {
		if r.Kind != identityharness.KindIDJAG || r.Fault == identityharness.FaultDuplicate || r.IssuedToken == "" {
			continue
		}
		parts := strings.Split(r.IssuedToken, ".")
		if len(parts) != 3 {
			t.Fatalf("an ID-JAG has %d parts, want a compact JWS", len(parts))
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		var claims map[string]any
		if err := json.Unmarshal(raw, &claims); err != nil {
			t.Fatal(err)
		}
		out = append(out, claims)
	}
	return out
}

// TestAuthorizeCallMapsAS1RefusalsAtAS1 maps AS-1's refusals of the ID-JAG
// exchange, injected where the harness does not model them; none reaches
// AS-2 or closes the session (#2535 done-when 7).
func TestAuthorizeCallMapsAS1RefusalsAtAS1(t *testing.T) {
	f := newHarnessFixture(t)
	for _, tc := range []struct {
		fault  identityharness.Fault
		code   identitybroker.Code
		reason identitybroker.Reason
	}{
		{identityharness.Fault{Error: "invalid_request", Reason: "actor_token_expired"}, identitybroker.CodeUnauthenticated, identitybroker.ReasonSVIDExpired},
		{identityharness.Fault{Error: "invalid_request", Reason: "svid_expired"}, identitybroker.CodeUnauthenticated, identitybroker.ReasonSVIDExpired},
		{identityharness.Fault{Error: "invalid_request", Reason: "approval_required"}, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied},
		{identityharness.Fault{Error: "invalid_request", Reason: "upstream_subject_missing"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Error: "invalid_request", Reason: "sub_id_missing"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Error: "invalid_request", Reason: "dpop_not_supported"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Error: "invalid_grant", Reason: "bound_elapsed"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Error: "invalid_request", Reason: "denied"}, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied},
		{identityharness.Fault{Error: "invalid_request", Reason: "signed_out"}, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSignedOut},
		{identityharness.Fault{Error: "invalid_request", Reason: "upstream_revoked"}, identitybroker.CodePermissionDenied, identitybroker.ReasonUpstreamRevoked},
		{identityharness.Fault{Error: "invalid_request", Reason: "owner_action_required"}, identitybroker.CodeFailedPrecondition, identitybroker.ReasonOwnerActionRequired},
		{identityharness.Fault{Error: "invalid_request", Reason: "grant_invalid"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Error: "invalid_target"}, identitybroker.CodeInternal, ""},
		{identityharness.Fault{Status: http.StatusServiceUnavailable, Error: "server_error"}, identitybroker.CodeUnavailable, ""},
	} {
		name := tc.fault.Reason
		if name == "" {
			name = tc.fault.Error
		}
		t.Run(name, func(t *testing.T) {
			exchanges, redemptions, decisions := f.as1.Count(identityharness.KindIDJAG), f.as2.Count(identityharness.KindRedemption), len(f.rec.Decisions())
			f.as1.FailNext(identityharness.KindIDJAG, tc.fault)
			_, err := f.authorize(ownerCall(f.s, f.cred))
			wantError(t, err, tc.code, tc.reason, f.cred)
			if tc.code == identitybroker.CodeInternal && tc.fault.Reason != "" && !strings.Contains(err.Error(), "("+tc.fault.Reason+")") {
				t.Fatalf("AuthorizeCall = %v, want the reason %s named", err, tc.fault.Reason)
			}
			f.wantCounts(t, exchanges+1, redemptions)
			d := f.rec.Decisions()
			if len(d) != decisions+1 || d[decisions].Code != tc.code || d[decisions].Reason != tc.reason {
				t.Fatalf("decisions = %+v, want one more with %s %q", d[decisions:], tc.code, tc.reason)
			}
			// The session stays open and its grant still works at AS-1.
			if _, err := f.authorize(ownerCall(f.s, f.cred)); err != nil {
				t.Fatalf("AuthorizeCall after the refusal: %v", err)
			}
			f.wantCounts(t, exchanges+2, redemptions+1)
		})
	}
}
