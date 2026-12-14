package authserverclient_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/stacklok/mecatl/identitybroker"
)

const grantJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"

func TestRedeemSendsTheForm(t *testing.T) {
	var form url.Values
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		form = r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"gw-secret-value","token_type":"Bearer","expires_in":300,"refresh_token":"rt-secret-value"}`))
	}))
	t.Cleanup(server.Close)
	res, err := newStubClient(t, server.URL, server.Client()).Redeem(t.Context(),
		identitybroker.Redemption{Assertion: identitybroker.NewToken("jag-secret-value"), Resource: testVMCP})
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	want := map[string]string{
		"grant_type":            grantJWTBearer,
		"assertion":             "jag-secret-value",
		"resource":              testVMCP,
		"client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
	}
	for name, value := range want {
		if got := form[name]; len(got) != 1 || got[0] != value {
			t.Errorf("form %s = %q, want %q", name, got, value)
		}
	}
	if form.Get("client_assertion") == "" || len(form) != len(want)+1 {
		t.Errorf("form has %d fields, want exactly %d with a client assertion", len(form), len(want)+1)
	}
	// The refresh token is not part of the result.
	if res.AccessToken.Value() != "gw-secret-value" || res.ExpiresIn != 5*time.Minute ||
		!reflect.DeepEqual(res, identitybroker.GatewayTokenResult{AccessToken: res.AccessToken, ExpiresIn: res.ExpiresIn}) {
		t.Fatalf("result = %+v, want the gateway token and 5m", res)
	}
}

func TestRedeemAcceptsBearerInAnyCase(t *testing.T) {
	for _, tokenType := range []string{"Bearer", "bearer", "BEARER"} {
		res, err := stubAnswering(t, http.StatusOK, `{"access_token":"gw-secret-value","token_type":"`+tokenType+`"}`).Redeem(t.Context(),
			identitybroker.Redemption{Assertion: identitybroker.NewToken("jag"), Resource: testVMCP})
		if err != nil || res.AccessToken.Value() != "gw-secret-value" || res.ExpiresIn != 0 {
			t.Fatalf("token_type %s: %+v, %v; want the token and no lifetime", tokenType, res, err)
		}
	}
}

func TestRedeemMalformedResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":          `not json`,
		"wrong member type": `{"access_token":5,"token_type":"Bearer"}`,
		"no access_token":   `{"token_type":"Bearer"}`,
		"no token_type":     `{"access_token":"gw-secret-value"}`,
		"not bearer":        `{"access_token":"gw-secret-value","token_type":"N_A"}`,
		"DPoP":              `{"access_token":"gw-secret-value","token_type":"DPoP"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := stubAnswering(t, http.StatusOK, body).Redeem(t.Context(),
				identitybroker.Redemption{Assertion: identitybroker.NewToken("jag-secret-value"), Resource: testVMCP})
			if !errors.Is(err, identitybroker.ErrMalformedResponse) || !errors.Is(err, identitybroker.ErrTransportConfiguration) ||
				!identitybroker.IsConfigurationFault(err) || identitybroker.IsUnavailable(err) {
				t.Fatalf("Redeem = %v, want a malformed response that is a configuration fault", err)
			}
			assertNoSecrets(t, err, "jag-secret-value", "gw-secret-value")
		})
	}
}

// TestRedeemReturnsTheResponsesCallEntry: the response's
// authorization_details member comes back as AS-2 wrote it, for the broker's
// output check; TestRedeemSendsTheForm shows it is nil when absent.
func TestRedeemReturnsTheResponsesCallEntry(t *testing.T) {
	for name, member := range map[string]string{
		"an entry": `[ {"server":"github", "type":"https://toolhive.dev/mcp_tool_call","method":"tools/list"} ]`,
		"null":     `null`,
		"a string": `"x"`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := stubAnswering(t, http.StatusOK, `{"access_token":"gw-secret-value","token_type":"Bearer","authorization_details":`+member+`}`).Redeem(t.Context(),
				identitybroker.Redemption{Assertion: identitybroker.NewToken("jag"), Resource: testVMCP})
			if err != nil || string(res.AuthorizationDetails) != member {
				t.Fatalf("Redeem = %+v, %v; want authorization_details %s as sent", res, err, member)
			}
		})
	}
}
