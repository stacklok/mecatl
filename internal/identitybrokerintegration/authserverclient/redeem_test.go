package authserverclient_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/adapter/authserverclient"
	"github.com/stacklok/mecatl/identitybroker/adapter/inprocesshttp"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest"
)

// TestRedeemAtRealAS2 redeems an ID-JAG from the real AS-1 at the real
// embedded AS-2, set up to trust that AS-1 through mcpbrokertest. Not
// parallel: StartAS2 sets an environment variable.
func TestRedeemAtRealAS2(t *testing.T) {
	as2Issuer, _, as2Resource, err := mcpbroker.AS2Endpoints(mcpbrokertest.CallbackURL)
	if err != nil {
		t.Fatal(err)
	}
	x := startIDJAGAS1(t, as2Issuer, as2Resource)
	signer := x.a.Signer
	keySet, err := json.Marshal(signer.JWKS())
	if err != nil {
		t.Fatal(err)
	}
	process := mcpbrokertest.StartAS2(t, identitybroker.BrokerClientID, keySet, mcpbrokertest.AS1{
		Issuer: x.a.Issuer(), JWKSURL: x.a.JWKSURL(), ActorIssuer: identitybroker.ActorIssuer(testActTrustDomain), Harness: x.a.Harness,
	})
	// AS-2 resolves only a user signed in at it.
	process.SignIn(t, identityharness.Alice)
	as2 := process.AS2
	jag, err := x.client.IssueIDJAG(t.Context(), x.request(as2.Issuer, as2.Resource))
	if err != nil {
		t.Fatalf("IssueIDJAG: %v", err)
	}

	// Keep AS-2's raw answers, to check what the client did not keep.
	var mu sync.Mutex
	var answers [][]byte
	hc := inprocesshttp.NewClient(as2.Handler(), func(*url.URL) error { return nil })
	base := hc.Transport
	hc.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		mu.Lock()
		answers = append(answers, raw)
		mu.Unlock()
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		return resp, err
	})
	c, err := authserverclient.New(authserverclient.Config{
		Issuer: as2.Issuer, TokenEndpoint: as2.TokenEndpoint, Assertions: signer, HTTPClient: hc,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Redeem(t.Context(), identitybroker.Redemption{Assertion: jag.IDJAG, Resource: as2.Resource})
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	if res.AccessToken.IsZero() || res.ExpiresIn <= 0 {
		t.Fatalf("result = %+v, want a gateway token with a lifetime", res)
	}
	mu.Lock()
	raw := slices.Clone(answers)
	mu.Unlock()
	var answer map[string]any
	if len(raw) != 1 || json.Unmarshal(raw[0], &answer) != nil {
		t.Fatalf("AS-2 answered %d times, want once with JSON", len(raw))
	}
	if _, ok := answer["refresh_token"]; ok {
		t.Fatal("AS-2 issued a refresh token with the gateway token")
	}

	// An ID-JAG redeems once; fosite gives no reason.
	_, err = c.Redeem(t.Context(), identitybroker.Redemption{Assertion: jag.IDJAG, Resource: as2.Resource})
	var refusal *identitybroker.ServerRefusal
	if !errors.As(err, &refusal) || refusal.Code != "invalid_grant" {
		t.Fatalf("second Redeem = %v, want invalid_grant", err)
	}
	assertNoSecrets(t, err, jag.IDJAG.Value(), res.AccessToken.Value())
}
