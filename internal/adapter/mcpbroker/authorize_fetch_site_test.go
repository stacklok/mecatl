package mcpbroker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
	"github.com/stacklok/mecatl/identitybroker/testutil/oauthbrowser"
)

const fetchSiteTestClient = "connect-client-id"

// seen is what a stub next handler received.
type seen struct {
	called bool
	req    *http.Request
	body   string
}

func (s *seen) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.called, s.req = true, r
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		s.body = string(b)
	}
	w.WriteHeader(http.StatusNoContent)
}

// prompts is every token of every prompt value in the URL query.
func (s *seen) prompts() []string {
	var tokens []string
	for _, v := range s.req.URL.Query()["prompt"] {
		tokens = append(tokens, strings.Fields(v)...)
	}
	return tokens
}

func (s *seen) hasConsent() bool {
	for _, p := range s.prompts() {
		if p == "consent" {
			return true
		}
	}
	return false
}

func fetchSiteRequest(method, target, body string, headers ...[2]string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for _, h := range headers {
		r.Header.Add(h[0], h[1])
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return r
}

func fetchSite(v string) [2]string { return [2]string{"Sec-Fetch-Site", v} }

func TestFetchSiteAllowedRequestsAreUntouched(t *testing.T) {
	for name, headers := range map[string][][2]string{
		"absent":      nil,
		"none":        {fetchSite("none")},
		"same-origin": {fetchSite("same-origin")},
	} {
		next := &seen{}
		r := fetchSiteRequest(http.MethodGet, "/oauth/authorize?client_id="+fetchSiteTestClient+"&prompt=login", "", headers...)
		requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
		if !next.called || next.req.URL.RawQuery != r.URL.RawQuery || next.hasConsent() {
			t.Fatalf("%s: next called %v, query %q; want the request untouched", name, next.called, next.req.URL.RawQuery)
		}
	}
}

func TestFetchSiteCrossSiteConnectRequestGetsConsentPrompt(t *testing.T) {
	two := [][2]string{fetchSite("none"), fetchSite("none")}
	for name, headers := range map[string][][2]string{
		"cross-site":  {fetchSite("cross-site")},
		"same-site":   {fetchSite("same-site")},
		"capitalised": {fetchSite("None")},
		"garbage":     {fetchSite("garbage")},
		"empty":       {fetchSite("")},
		"two lines":   two,
	} {
		for _, existing := range []string{"", "&prompt=login"} {
			next := &seen{}
			original := "/oauth/authorize?response_type=code&client_id=" + fetchSiteTestClient + "&redirect_uri=https%3A%2F%2Fx.example%2Fcb&state=a+b" + existing
			r := fetchSiteRequest(http.MethodGet, original, "", headers...)
			var noted []string
			requireConsentForCrossSite(next, fetchSiteTestClient, func(_ context.Context, site string) { noted = append(noted, site) }).ServeHTTP(httptest.NewRecorder(), r)
			if !next.called || !next.hasConsent() {
				t.Fatalf("%s%s: next called %v, prompts %v; want consent", name, existing, next.called, next.prompts())
			}
			if existing != "" && !slicesContain(next.prompts(), "login") {
				t.Fatalf("%s: prompts %v lost the existing login", name, next.prompts())
			}
			q := next.req.URL.Query()
			if q.Get("state") != "a b" || q.Get("redirect_uri") != "https://x.example/cb" || q.Get("response_type") != "code" || q.Get("client_id") != fetchSiteTestClient {
				t.Fatalf("%s: query %v changed other parameters", name, q)
			}
			if len(noted) != 1 {
				t.Fatalf("%s: noted %v, want once", name, noted)
			}
			if r.URL.String() != original {
				t.Fatalf("%s: the original request was mutated: %s", name, r.URL)
			}
		}
	}
}

func slicesContain(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestFetchSiteRepeatedClientIDCountsAsTheConnectClient(t *testing.T) {
	for _, query := range []string{
		"client_id=other&client_id=" + fetchSiteTestClient,
		"client_id=" + fetchSiteTestClient + "&client_id=other",
	} {
		next := &seen{}
		r := fetchSiteRequest(http.MethodGet, "/oauth/authorize?"+query, "", fetchSite("cross-site"))
		requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
		if !next.hasConsent() {
			t.Fatalf("%s: no consent prompt", query)
		}
	}
	next := &seen{}
	body := "client_id=other&client_id=" + fetchSiteTestClient
	r := fetchSiteRequest(http.MethodPost, "/oauth/authorize", body, fetchSite("cross-site"))
	requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
	if !next.hasConsent() || next.body != body {
		t.Fatalf("repeated client_id in a POST body: prompts %v, body %q", next.prompts(), next.body)
	}
}

func TestFetchSitePostBodyIsFoundAndStillReadable(t *testing.T) {
	next := &seen{}
	body := "response_type=code&client_id=" + fetchSiteTestClient + "&state=s&prompt=login"
	r := fetchSiteRequest(http.MethodPost, "/oauth/authorize", body, fetchSite("cross-site"))
	requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
	if !next.hasConsent() || next.body != body {
		t.Fatalf("POST: prompts %v, body %q; want consent in the URL query and the whole body", next.prompts(), next.body)
	}
	if err := next.req.ParseForm(); err == nil && !slicesContain(next.req.Form["prompt"], "consent") {
		t.Fatalf("merged form prompts %v miss consent", next.req.Form["prompt"])
	}

	// A body past the limit cannot be searched, so it counts as the connect
	// client's; ToolHive still gets every byte.
	next = &seen{}
	big := "pad=" + strings.Repeat("a", maxAuthorizeFormBytes+10)
	r = fetchSiteRequest(http.MethodPost, "/oauth/authorize", big, fetchSite("cross-site"))
	requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
	if !next.hasConsent() || next.body != big {
		t.Fatalf("oversized POST: consent %v, body length %d, want consent and %d bytes", next.hasConsent(), len(next.body), len(big))
	}
}

func TestFetchSiteOtherClientsAreNeverTouched(t *testing.T) {
	for _, r := range []*http.Request{
		fetchSiteRequest(http.MethodGet, "/oauth/authorize?client_id=enrollment", "", fetchSite("cross-site")),
		fetchSiteRequest(http.MethodGet, "/oauth/authorize", "", fetchSite("cross-site")),
		fetchSiteRequest(http.MethodPost, "/oauth/consent", "client_id=enrollment&handle=h", fetchSite("cross-site")),
	} {
		next := &seen{}
		before := r.URL.RawQuery
		requireConsentForCrossSite(next, fetchSiteTestClient, nil).ServeHTTP(httptest.NewRecorder(), r)
		if !next.called || next.req.URL.RawQuery != before || next.hasConsent() {
			t.Fatalf("%s %s: query %q, want it untouched", r.Method, r.URL, next.req.URL.RawQuery)
		}
	}
}

func TestFetchSiteWithoutConnectClientReturnsNext(t *testing.T) {
	next := &seen{}
	got := requireConsentForCrossSite(next, "", nil)
	if got != http.Handler(next) {
		t.Fatal("without a connect client the handler is not next itself")
	}
}

// headerTransport adds Sec-Fetch-Site to every request, as a browser does
// along a page-started redirect chain.
type headerTransport struct {
	next http.RoundTripper
	site string
}

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Sec-Fetch-Site", h.site)
	return h.next.RoundTrip(r)
}

// getWith is get with extra request headers.
func getWith(t *testing.T, browser *http.Client, link string, headers map[string][]string) (int, string, http.Header) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range headers {
		for _, v := range vs {
			request.Header.Add(k, v)
		}
	}
	response, err := browser.Do(request)
	if err != nil {
		t.Fatalf("GET %s: %v", link, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(body), response.Header
}

func redirectsToIdP(t *testing.T, g *servedGateway, header http.Header) bool {
	t.Helper()
	idp, err := url.Parse(g.as1.a.Harness.IdP.AuthorizationEndpoint())
	if err != nil {
		t.Fatal(err)
	}
	location, err := url.Parse(header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return location.Host == idp.Host && location.Path == idp.Path
}

// TestConnectClientAuthorizeHonoursFetchSite: at the real AS-2, a request
// for the connect client skips the consent page when it carries no
// Sec-Fetch-Site or "none" or "same-origin", and gets the consent page,
// counted, when another site sent it.
func TestConnectClientAuthorizeHonoursFetchSite(t *testing.T) {
	g := serveGateway(t, startTrustedAS1(t), true)
	connect := g.process.Runtime.connect.route
	link := authorizeLink(g, connect.clientID, connect.callbackURL)
	for name, headers := range map[string]map[string][]string{
		"absent": nil, "none": {"Sec-Fetch-Site": {"none"}}, "same-origin": {"Sec-Fetch-Site": {"same-origin"}},
	} {
		status, page, header := getWith(t, g.browser(t, false), link, headers)
		if isConsentPage(status, page) || status != http.StatusFound && status != http.StatusSeeOther || !redirectsToIdP(t, g, header) {
			t.Fatalf("%s: status %d, location %q; want a redirect to the company IdP", name, status, header.Get("Location"))
		}
		if n := g.consentPages.Load(); n != 0 {
			t.Fatalf("%s: %d consent pages, want 0", name, n)
		}
	}
	for i, site := range []string{"cross-site", "same-site"} {
		status, page, header := getWith(t, g.browser(t, false), link, map[string][]string{"Sec-Fetch-Site": {site}})
		if !isConsentPage(status, page) || header.Get("Location") != "" {
			t.Fatalf("%s: status %d, location %q; want ToolHive's consent page", site, status, header.Get("Location"))
		}
		if n := g.consentPages.Load(); int(n) != i+1 {
			t.Fatalf("%s: %d consent pages, want %d", site, n, i+1)
		}
	}
}

// TestCrossSiteConnectSignInCompletesAfterApproval: when another site sends
// the browser to the connect link, the user must approve on ToolHive's
// consent page; after that the sign-in completes as usual.
func TestCrossSiteConnectSignInCompletesAfterApproval(t *testing.T) {
	_, g := serveEntraGateway(t)
	browser := g.browser(t, true)
	browser.Transport = headerTransport{next: browser.Transport, site: "cross-site"}
	g.as1.a.Harness.IdP.SignInNextAs(identityharness.Alice)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, g.process.Runtime.connectLink(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := oauthbrowser.Approve(browser, request)
	if err != nil {
		t.Fatalf("approve the connect sign-in: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	page, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	wantRetryPage(t, "the cross-site connect", response.StatusCode, string(page))
	if n := g.consentPages.Load(); n != 1 {
		t.Fatalf("%d consent pages, want 1", n)
	}
	if g.provider.LastIssued() == "" {
		t.Fatal("the approved sign-in did not connect the provider")
	}
}

// TestCrossSiteEnrollmentClientUnchanged: the enrollment client's consent
// page does not depend on Sec-Fetch-Site.
func TestCrossSiteEnrollmentClientUnchanged(t *testing.T) {
	g := serveGateway(t, startTrustedAS1(t), true)
	link := authorizeLink(g, g.process.protectedTarget.clientID, g.server.URL+"/callback")
	status, page, _ := getWith(t, g.browser(t, false), link, map[string][]string{"Sec-Fetch-Site": {"cross-site"}})
	if !isConsentPage(status, page) || g.consentPages.Load() != 1 {
		t.Fatalf("status %d, %d consent pages; want the consent page once", status, g.consentPages.Load())
	}
}
