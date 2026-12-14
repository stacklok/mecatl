package authserverclient_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/identitybroker/adapter/authserverclient"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

// The helpers here are copies of the broker module's authserverclient test
// helpers of the same names, which its own tests keep using.

const (
	testAgentID = "ag_7hq2x9"
	testSVID    = "svid-alice"
)

// testActTrustDomain is the agent trust domain of the real AS-1's ID-JAGs.
const testActTrustDomain = "agents.test"

// testCallEntry is the call entry the tests' ID-JAG exchanges carry.
var testCallEntry = `[{"type":"https://toolhive.dev/mcp_tool_call","server":"github","tool":"github.pull_request_read","arguments_sha256":"` + strings.Repeat("ab", 32) + `","operation_id":"op-pr42-001"}]`

// idjagAS1 is the real AS-1 issuing ID-JAGs, the broker's client for it
// behind faults, and a grant held for Alice whose agent presents actor.
type idjagAS1 struct {
	a      *as1servertest.AS1
	faults *identityharness.FaultTransport
	client *authserverclient.Client
	// access is Alice's access token, and grant the refresh token it was
	// exchanged for.
	access, grant identitybroker.Token
	actor         string
}

// startIDJAGAS1 starts the real AS-1 issuing ID-JAGs for as2Issuer and
// as2Resource, checking actor tokens with realAS1Verifier, and opens a grant
// for Alice there.
func startIDJAGAS1(t *testing.T, as2Issuer, as2Resource string) *idjagAS1 {
	t.Helper()
	h := identityharness.New(t)
	a := as1servertest.Start(t, h, as1servertest.IssueIDJAGs(testActTrustDomain, as2Issuer, as2Resource))
	x := &idjagAS1{a: a, actor: actorJWT(t, identitybroker.ActorIssuer(testActTrustDomain)+"/session/s1/agent/main")}
	alice := h.Owner(identityharness.Alice)
	if err := a.Server.UseCredentialVerifier(realAS1Verifier{alice: identitybroker.Owner{Issuer: alice.Issuer, Subject: alice.Subject}, actor: x.actor}); err != nil {
		t.Fatal(err)
	}
	hc := a.HTTPClient()
	x.faults = identityharness.NewFaultTransport(hc.Transport, a.Server.TokenEndpoint())
	hc.Transport = x.faults
	var err error
	if x.client, err = authserverclient.New(authserverclient.Config{
		Issuer: a.Issuer(), TokenEndpoint: a.Server.TokenEndpoint(), Assertions: a.Signer, HTTPClient: hc,
	}); err != nil {
		t.Fatal(err)
	}
	x.access = a.SignIn(t, as1servertest.SignIn{User: identityharness.Alice})
	exchanged, err := x.client.Exchange(t.Context(), identitybroker.TokenExchange{SubjectToken: x.access, Grant: sessionGrant(time.Time{})})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	x.grant = exchanged.RefreshToken
	return x
}

// request is the ID-JAG request for Alice's agent at as2Issuer and
// as2Resource.
func (x *idjagAS1) request(as2Issuer, as2Resource string) identitybroker.IDJAGRequest {
	req := idjagRequest(x.grant, as2Issuer, as2Resource)
	req.ActorToken = identitybroker.NewToken(x.actor)
	return req
}

func idjagRequest(grant identitybroker.Token, audience, resource string) identitybroker.IDJAGRequest {
	return identitybroker.IDJAGRequest{
		SubjectToken: grant, ActorToken: identitybroker.NewToken(testSVID),
		Audience: audience, Resource: resource, AuthorizationDetails: json.RawMessage(testCallEntry),
	}
}

// sessionGrant is the entry the broker core sends at session open.
func sessionGrant(expiresAt time.Time) identitybroker.ExchangeGrant {
	return identitybroker.ExchangeGrant{
		Type: identitybroker.ExchangeGrantType, IssuableTokenTypes: []string{identitybroker.TokenTypeIDJAG}, ExpiresAt: expiresAt,
	}
}

// realAS1Verifier accepts actor as Alice's agent testAgentID of trust domain
// agents.test and denies everything else, standing in for the broker's
// CredentialVerifier at the real AS-1.
type realAS1Verifier struct {
	alice identitybroker.Owner
	actor string
}

func (realAS1Verifier) VerifyCredential(context.Context, identitybroker.VerifyCredentialRequest) (identitybroker.VerifiedAgent, error) {
	return identitybroker.VerifiedAgent{}, errors.New("realAS1Verifier: VerifyCredential is not AS-1's check")
}

func (v realAS1Verifier) VerifyCredentialForOwner(_ context.Context, req identitybroker.VerifyCredentialForOwnerRequest) (identitybroker.VerifiedAgent, error) {
	if req.Owner != v.alice || req.Credential.Value() != v.actor {
		return identitybroker.VerifiedAgent{}, identitybroker.ReasonError(identitybroker.ReasonDenied, "not the test agent")
	}
	actIssuer := identitybroker.ActorIssuer(testActTrustDomain)
	return identitybroker.VerifiedAgent{
		Agent: identitybroker.AgentRef{Subject: actIssuer + "/session/s1/agent/main"}, AgentID: testAgentID,
		ActorID: actIssuer + "/agent/" + testAgentID, ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

// actorJWT is a JWT standing in for an agent's SVID; realAS1Verifier compares
// it byte for byte.
func actorJWT(t *testing.T, sub string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"sub": sub, "aud": "mecatl-broker", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// assertNoSecrets fails t if err's message carries any of secrets.
func assertNoSecrets(t *testing.T, err error, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(err.Error(), s) {
			t.Fatalf("error %q discloses a secret value", err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
