package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/html"
)

const (
	testClientID     = "calendar-client"
	testClientSecret = "calendar-secret" // #nosec G101 -- a test fixture's secret, not a credential.
	testRedirectURI  = "https://as2.example/oauth/callback"
)

// bearerTransport adds a bearer to every request, as the gateway does.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(r)
}

// loginForm is the provider page's form: its action, hidden fields, and
// other input names.
type loginForm struct {
	action string
	hidden url.Values
	inputs []string
}

func parseLoginForm(t *testing.T, body []byte) loginForm {
	t.Helper()
	form := loginForm{hidden: url.Values{}}
	tokens := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			if err := tokens.Err(); !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			return form
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := tokens.Token()
			attrs := map[string]string{}
			for _, a := range tok.Attr {
				attrs[a.Key] = a.Val
			}
			switch {
			case tok.Data == "form":
				form.action = attrs["action"]
			case tok.Data == "input" && attrs["type"] == "hidden":
				form.hidden.Add(attrs["name"], attrs["value"])
			case tok.Data == "input":
				form.inputs = append(form.inputs, attrs["name"])
			}
		}
	}
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = slices.Clone(vs)
	}
	return out
}

func getJSON(t *testing.T, client *http.Client, u string, into any) {
	t.Helper()
	resp, err := client.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", u, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatal(err)
	}
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

func postToken(t *testing.T, client *http.Client, endpoint string, form url.Values, basic bool) (int, tokenResponse) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basic {
		req.SetBasicAuth(url.QueryEscape(testClientID), url.QueryEscape(testClientSecret))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func TestProviderSignInTokenAndBackendCall(t *testing.T) {
	provider := httptest.NewTLSServer(newProvider(testClientID, testClientSecret))
	t.Cleanup(provider.Close)
	backend := httptest.NewTLSServer(newBackend())
	t.Cleanup(func() { backend.CloseClientConnections(); backend.Close() })
	// httptest's TLS servers share one certificate, so either client trusts both.
	client := provider.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	verifier := "a-pkce-verifier-that-is-long-enough-for-the-fixture-test"
	sum := sha256.Sum256([]byte(verifier))
	request := url.Values{
		"response_type": {"code"}, "client_id": {testClientID}, "redirect_uri": {testRedirectURI},
		"state": {"st"}, "scope": {"openid"}, "access_type": {"offline"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	// withoutPKCE is the request with an absent or non-S256 PKCE challenge.
	withoutPKCE := map[string]func(url.Values){
		"no challenge":    func(v url.Values) { v.Del("code_challenge") },
		"no method":       func(v url.Values) { v.Del("code_challenge_method") },
		"plain challenge": func(v url.Values) { v.Set("code_challenge_method", "plain") },
	}
	for name, edit := range withoutPKCE {
		refused := cloneValues(request)
		edit(refused)
		resp, err := client.Get(provider.URL + "/authorize?" + refused.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET /authorize with %s: status %d, want 400", name, resp.StatusCode)
		}
	}
	resp, err := client.Get(provider.URL + "/authorize?" + request.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /authorize: status %d: %s", resp.StatusCode, page)
	}
	form := parseLoginForm(t, page)
	if form.action != "/authorize" || !slices.Contains(form.inputs, "username") || form.hidden.Get("state") != "st" {
		t.Fatalf("login form = %+v, want a username input posting the request to /authorize", form)
	}

	values := form.hidden
	values.Set("username", "alice")
	for name, edit := range withoutPKCE {
		refused := cloneValues(values)
		edit(refused)
		resp, err := client.PostForm(provider.URL+form.action, refused)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /authorize with %s: status %d, want 400", name, resp.StatusCode)
		}
	}
	resp, err = client.PostForm(provider.URL+form.action, values)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	location, err := resp.Location()
	if resp.StatusCode != http.StatusFound || err != nil || !strings.HasPrefix(location.String(), testRedirectURI+"?") {
		t.Fatalf("POST /authorize: status %d, location %v (%v)", resp.StatusCode, location, err)
	}
	code := location.Query().Get("code")
	if code == "" || location.Query().Get("state") != "st" {
		t.Fatalf("redirect query %v, want a code and the state", location.Query())
	}

	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {testRedirectURI}, "code_verifier": {"wrong"}}
	if status, body := postToken(t, client, provider.URL+"/token", exchange, true); status != http.StatusBadRequest || body.Error != "invalid_grant" {
		t.Fatalf("exchange with a wrong verifier = %d %+v, want invalid_grant", status, body)
	}
	// Each failed exchange spends its code; sign in again for the next.
	signIn := func() string {
		t.Helper()
		resp, err := client.PostForm(provider.URL+form.action, values)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		location, _ := resp.Location()
		return location.Query().Get("code")
	}
	exchange.Set("code", signIn())
	exchange.Del("code_verifier")
	if status, body := postToken(t, client, provider.URL+"/token", exchange, true); status != http.StatusBadRequest || body.Error != "invalid_grant" {
		t.Fatalf("exchange without a verifier = %d %+v, want invalid_grant", status, body)
	}
	exchange.Set("code", signIn())
	exchange.Set("code_verifier", verifier)
	wrongSecret := url.Values{"client_id": {testClientID}, "client_secret": {"nope"}}
	for k, v := range exchange {
		wrongSecret[k] = v
	}
	if status, body := postToken(t, client, provider.URL+"/token", wrongSecret, false); status != http.StatusUnauthorized || body.Error != "invalid_client" {
		t.Fatalf("exchange with a wrong secret = %d %+v, want invalid_client", status, body)
	}
	status, issued := postToken(t, client, provider.URL+"/token", exchange, true)
	if status != http.StatusOK || issued.AccessToken == "" || issued.RefreshToken == "" || issued.TokenType != "Bearer" || issued.ExpiresIn != 3600 || issued.Scope != "openid" {
		t.Fatalf("exchange = %d %+v", status, issued)
	}
	if status, body := postToken(t, client, provider.URL+"/token", exchange, true); status != http.StatusBadRequest || body.Error != "invalid_grant" {
		t.Fatalf("code reuse = %d %+v, want invalid_grant", status, body)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {issued.RefreshToken}, "client_id": {testClientID}, "client_secret": {testClientSecret}}
	status, refreshed := postToken(t, client, provider.URL+"/token", refresh, false)
	if status != http.StatusOK || refreshed.AccessToken == "" || refreshed.AccessToken == issued.AccessToken {
		t.Fatalf("refresh = %d %+v", status, refreshed)
	}

	var tokens []issuedToken
	getJSON(t, client, provider.URL+"/test/issued", &tokens)
	if want := []issuedToken{{"alice", issued.AccessToken}, {"alice", refreshed.AccessToken}}; !slices.Equal(tokens, want) {
		t.Fatalf("/test/issued = %v, want %v", tokens, want)
	}

	resp, err = client.Post(backend.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("unauthenticated MCP request: status %d, want 401 with a Bearer challenge", resp.StatusCode)
	}
	mcpClient := &http.Client{Transport: bearerTransport{token: issued.AccessToken, base: backend.Client().Transport}}
	session, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "v1"}, nil).Connect(t.Context(),
		&mcpsdk.StreamableClientTransport{Endpoint: backend.URL + "/mcp", HTTPClient: mcpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "echo", Arguments: map[string]any{"a": 1}})
	if err != nil {
		t.Fatalf("call echo: %v", err)
	}
	if text, ok := result.Content[0].(*mcpsdk.TextContent); result.IsError || !ok || text.Text != "echoed" {
		t.Fatalf("echo result = %+v", result)
	}

	var calls []toolCall
	getJSON(t, client, backend.URL+"/test/calls", &calls)
	if want := []toolCall{{"Bearer " + issued.AccessToken, "echo"}}; !slices.Equal(calls, want) {
		t.Fatalf("/test/calls = %v, want %v", calls, want)
	}
}

func TestRunValidatesFlags(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no TLS":               {"--role", "backend"},
		"unknown role":         {"--role", "other", "--tls-cert", "c", "--tls-key", "k"},
		"provider sans client": {"--role", "provider", "--tls-cert", "c", "--tls-key", "k"},
		"empty secret":         {"--role", "provider", "--tls-cert", "c", "--tls-key", "k", "--client-id", "x", "--client-secret-file", empty},
	} {
		if err := run(args); err == nil {
			t.Errorf("%s: run(%v) succeeded", name, args)
		}
	}
}
