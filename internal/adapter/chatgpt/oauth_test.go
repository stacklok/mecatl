//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

const testEmail = "user@example.com"

// oauthFake serves discovery, JWKS, token, and revocation endpoints offline.
// An unexpected URL fails the test, so a followed redirect is caught.
type oauthFake struct {
	t    *testing.T
	keys testKeys

	mu      sync.Mutex
	subject string
	email   string
	scope   string
	nonce   string
	issued  int
	hits    map[string]int

	tokenFn    func(form url.Values) (int, []byte, http.Header)
	tokenForms []url.Values

	revokeStatus []int
	revokeHook   func(*http.Request) error
	revokeForms  []url.Values
	deadlines    []time.Time
}

func newOAuthFake(t *testing.T) *oauthFake {
	return &oauthFake{
		t: t, keys: loadKeys(t), subject: testSubject, email: testEmail,
		scope: strings.Join(DefaultScopes, " "), hits: map[string]int{},
	}
}

func (f *oauthFake) set(fn func(*oauthFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *oauthFake) count(u string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[u]
}

func (f *oauthFake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := req.URL.String()
	f.hits[u]++
	var form url.Values
	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if form, err = url.ParseQuery(string(data)); err != nil {
			return nil, err
		}
	}
	post := req.Method == http.MethodPost && req.Header.Get("Content-Type") == "application/x-www-form-urlencoded"
	switch {
	case u == DiscoveryURL && req.Method == http.MethodGet:
		if d, ok := req.Context().Deadline(); ok {
			f.deadlines = append(f.deadlines, d)
		}
		return httpResponse(req, http.StatusOK, mustJSON(f.t, map[string]any{
			"issuer": Issuer, "jwks_uri": testJWKSURI, "revocation_endpoint": testRevoke,
		}), nil), nil
	case u == testJWKSURI && req.Method == http.MethodGet:
		return httpResponse(req, http.StatusOK, mustJSON(f.t, map[string]any{
			"keys": []map[string]any{rsaJWK("k1", &f.keys.rsa.PublicKey)},
		}), nil), nil
	case u == TokenEndpoint && post && req.Header.Get("Accept") == "application/json":
		f.tokenForms = append(f.tokenForms, form)
		if f.tokenFn != nil {
			status, body, header := f.tokenFn(form)
			return httpResponse(req, status, body, header), nil
		}
		return httpResponse(req, http.StatusOK, f.tokenBody(form.Get("client_id")), nil), nil
	case u == testRevoke && post:
		f.revokeForms = append(f.revokeForms, form)
		if d, ok := req.Context().Deadline(); ok {
			f.deadlines = append(f.deadlines, d)
		}
		if f.revokeHook != nil {
			if err := f.revokeHook(req); err != nil {
				return nil, err
			}
		}
		status := http.StatusOK
		if n := len(f.revokeForms); n <= len(f.revokeStatus) {
			status = f.revokeStatus[n-1]
		}
		header := http.Header{}
		if isRedirectStatus(status) {
			header.Set("Location", "https://evil.example/revoke")
		}
		return httpResponse(req, status, []byte(`{}`), header), nil
	default:
		f.t.Errorf("unexpected %s request to %s", req.Method, u)
		return httpResponse(req, http.StatusNotFound, nil, nil), nil
	}
}

// tokenBody is a successful authorization_code response for clientID. The
// caller holds f.mu.
func (f *oauthFake) tokenBody(clientID string) []byte {
	f.issued++
	n := string(rune('0' + f.issued))
	claims := with(baseClaims(testEpoch), "aud", clientID, "sub", f.subject, "nonce", f.nonce, "email", f.email)
	return mustJSON(f.t, map[string]any{
		"access_token":        "at-SECRET-" + n,
		"refresh_token":       "rt-SECRET-" + n,
		"id_token":            sign(f.t, jwt.SigningMethodRS256, f.keys.rsa, "k1", claims, nil),
		"token_type":          "bearer",
		"expires_in":          3600,
		"scope":               f.scope,
		"earliest_refresh_at": testEpoch.Add(30 * time.Minute).Format(time.RFC3339),
	})
}

// fakeLauncher plays the browser: it records the authorization URL, proves
// .chatgpt-store.lock is free, and calls the real loopback callback.
type fakeLauncher struct {
	t        *testing.T
	root     string
	fake     *oauthFake
	clientID string
	// callback overrides the callback query built from the authorization query.
	callback func(q url.Values) url.Values

	opened      []url.Values
	lockChecked int
}

func (l *fakeLauncher) Open(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != AuthorizeEndpoint {
		l.t.Errorf("authorization endpoint = %q", got)
	}
	q := u.Query()
	l.opened = append(l.opened, q)

	lockCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	err = withStoreLock(lockCtx, l.root, false, func(string, *os.Root) error { return nil })
	cancel()
	if err != nil {
		l.t.Errorf(".chatgpt-store.lock held during the browser wait: %v", err)
	} else {
		l.lockChecked++
	}

	l.fake.set(func(f *oauthFake) { f.nonce = q.Get("nonce") })
	params := url.Values{"state": {q.Get("state")}, "code": {"auth-code-SECRET"}, "iss": {Issuer}}
	if l.clientID != "" {
		params.Set("client_id", l.clientID)
	}
	if l.callback != nil {
		params = l.callback(q)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.Get("redirect_uri")+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

type siwcEnv struct {
	t        *testing.T
	root     string
	kr       *spyKeyring
	fake     *oauthFake
	launcher *fakeLauncher
}

func newSIWCEnv(t *testing.T) *siwcEnv {
	root := newRoot(t)
	fake := newOAuthFake(t)
	return &siwcEnv{
		t: t, root: root, kr: &spyKeyring{}, fake: fake,
		launcher: &fakeLauncher{t: t, root: root, fake: fake, clientID: testClientID},
	}
}

func fixedNow() time.Time { return testEpoch }

func (e *siwcEnv) loginOptions() LoginOptions {
	return LoginOptions{
		Root: e.root, CredentialStoreMode: credentialbackend.ModeKeyring, Launcher: e.launcher,
		Transport: e.fake, Keyring: e.kr, Now: fixedNow,
	}
}

func (e *siwcEnv) logoutOptions() LogoutOptions {
	return LogoutOptions{
		Root: e.root, Transport: e.fake, Keyring: e.kr, Now: fixedNow,
		revocationBackoff: func(int) time.Duration { return 0 },
	}
}

func (e *siwcEnv) login() LoginResult {
	e.t.Helper()
	res, err := Login(context.Background(), e.loginOptions())
	if err != nil {
		e.t.Fatalf("Login: %v", err)
	}
	return res
}

func (e *siwcEnv) registrations() registrations {
	e.t.Helper()
	handle, err := os.OpenRoot(e.root)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	regs, err := readRegistrations(handle)
	if err != nil {
		e.t.Fatalf("readRegistrations: %v", err)
	}
	return regs
}

func (e *siwcEnv) noRegistrations() {
	e.t.Helper()
	if _, err := os.Stat(filepath.Join(e.root, registrationsFile)); !errors.Is(err, os.ErrNotExist) {
		e.t.Fatalf("registrations.json written: %v", err)
	}
}

// record returns the stored record for clientID.
func (e *siwcEnv) record(clientID string) (credentialstore.Record, error) {
	e.t.Helper()
	store, _, err := credentialbackend.OpenExisting(context.Background(), e.root, backendConfig(e.kr))
	if err != nil {
		e.t.Fatalf("OpenExisting: %v", err)
	}
	defer func() { _ = store.Close() }()
	return store.Get(context.Background(), []byte(clientID))
}

func (e *siwcEnv) bundle(clientID string) TokenBundle {
	e.t.Helper()
	rec, err := e.record(clientID)
	if err != nil {
		e.t.Fatalf("Get: %v", err)
	}
	b, err := decodeTokenBundle(rec.Value)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *siwcEnv) readFile(name string) []byte {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.root, name))
	if err != nil {
		e.t.Fatal(err)
	}
	return data
}

func assertRandomToken(t *testing.T, name, v string) {
	t.Helper()
	raw, err := base64.RawURLEncoding.Strict().DecodeString(v)
	if err != nil || len(raw) != 32 {
		t.Errorf("%s = %q is not 32 base64url bytes", name, v)
	}
}

func TestLoginInitialRegistration(t *testing.T) {
	e := newSIWCEnv(t)
	res := e.login()
	if res != (LoginResult{ClientID: testClientID, Email: testEmail, Backend: credentialbackend.BackendKeyring, NewlyPinned: true}) {
		t.Fatalf("result = %+v", res)
	}
	if e.launcher.lockChecked != 1 {
		t.Fatalf("lock checked %d times", e.launcher.lockChecked)
	}

	q := e.launcher.opened[0]
	hostID, err := readHostID(openRoot(t, e.root))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"response_type": "code", "client_id": DynamicRegistrationClientID, "agent_name_hint": "Mecatl",
		"ext_agent_host_id": hostID, "scope": "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
		"code_challenge_method": "S256", "resource": "https://api.openai.com/v1",
	}
	for k, v := range want {
		if got := q[k]; len(got) != 1 || got[0] != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	for _, k := range []string{"redirect_uri", "state", "nonce", "code_challenge"} {
		if len(q[k]) != 1 {
			t.Errorf("%s = %q", k, q[k])
		}
	}
	if len(q) != len(want)+4 {
		t.Errorf("unexpected authorization parameters: %v", q)
	}
	assertRandomToken(t, "state", q.Get("state"))
	assertRandomToken(t, "nonce", q.Get("nonce"))
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || redirect.Scheme != "http" || redirect.Hostname() != "127.0.0.1" || redirect.Port() == "" || redirect.Path != "/auth/callback" {
		t.Errorf("redirect_uri = %q", q.Get("redirect_uri"))
	}

	if len(e.fake.tokenForms) != 1 {
		t.Fatalf("token requests = %d", len(e.fake.tokenForms))
	}
	form := e.fake.tokenForms[0]
	for k, v := range map[string]string{
		"grant_type": "authorization_code", "code": "auth-code-SECRET", "redirect_uri": q.Get("redirect_uri"),
		"client_id": testClientID, "resource": APIBaseURL,
	} {
		if form.Get(k) != v {
			t.Errorf("token %s = %q, want %q", k, form.Get(k), v)
		}
	}
	verifier := form.Get("code_verifier")
	assertRandomToken(t, "code_verifier", verifier)
	if pkceChallenge(verifier) != q.Get("code_challenge") {
		t.Error("code_challenge is not S256(code_verifier)")
	}
	if len(form) != 6 {
		t.Errorf("token form = %v", form)
	}

	b := e.bundle(testClientID)
	if b.accessToken != "at-SECRET-1" || b.refreshToken != "rt-SECRET-1" || b.tokenType != "Bearer" ||
		!b.expiresAt.Equal(testEpoch.Add(time.Hour)) || !b.earliestRefreshAt.Equal(testEpoch.Add(30*time.Minute)) ||
		!b.savedAt.Equal(testEpoch) || !slices.Equal(b.scopes, DefaultScopes) {
		t.Fatalf("bundle = %+v", b)
	}
	regs := e.registrations()
	reg := regs.Registrations[testClientID]
	if regs.ActiveClientID != testClientID || reg.Subject != testSubject || reg.Email != testEmail ||
		!reg.PlanUsageEnabled || reg.SignedOut || reg.Issuer != Issuer || !reg.UpdatedAt.Equal(testEpoch) {
		t.Fatalf("registrations = %+v", regs)
	}
}

func TestLoginNoBrowserRequiresWriter(t *testing.T) {
	e := newSIWCEnv(t)
	opts := e.loginOptions()
	opts.NoBrowser = true
	if _, err := Login(context.Background(), opts); err == nil {
		t.Fatal("NoBrowser without URLWriter succeeded")
	}
	if _, err := os.Stat(e.root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root created before option validation: %v", err)
	}
}

func TestReauthReturningClient(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	hostBefore := e.readFile(hostFile)
	// The re-authorization callback may omit client_id.
	e.launcher.clientID = ""
	res := e.login()
	if res != (LoginResult{ClientID: testClientID, Email: testEmail, Backend: credentialbackend.BackendKeyring}) {
		t.Fatalf("result = %+v", res)
	}
	q := e.launcher.opened[1]
	if q.Get("client_id") != testClientID || q.Get("login_hint") != testEmail ||
		q.Get("ext_agent_host_id") != e.launcher.opened[0].Get("ext_agent_host_id") {
		t.Fatalf("re-auth query = %v", q)
	}
	for _, k := range []string{"agent_name_hint", "id_token_hint", "prompt"} {
		if q.Has(k) {
			t.Errorf("re-auth sent %s", k)
		}
	}
	if q.Get("state") == e.launcher.opened[0].Get("state") || q.Get("nonce") == e.launcher.opened[0].Get("nonce") {
		t.Error("state or nonce reused across attempts")
	}
	if got := e.fake.tokenForms[1].Get("client_id"); got != testClientID {
		t.Fatalf("token client_id = %q", got)
	}
	if b := e.bundle(testClientID); b.accessToken != "at-SECRET-2" {
		t.Fatal("re-auth did not replace the bundle")
	}
	if !bytes.Equal(hostBefore, e.readFile(hostFile)) {
		t.Fatal("host.json changed")
	}
}

func TestLoginScopeGate(t *testing.T) {
	e := newSIWCEnv(t)
	e.fake.scope = "openid profile email offline_access"
	res, err := Login(context.Background(), e.loginOptions())
	if !errors.Is(err, ErrPlanUsageNotEnabled) || errors.Is(err, oauthlogin.ErrAuthorizationFailed) {
		t.Fatalf("err = %v", err)
	}
	if res != (LoginResult{ClientID: testClientID, Email: testEmail, Backend: credentialbackend.BackendKeyring, NewlyPinned: true}) {
		t.Fatalf("result = %+v", res)
	}
	regs := e.registrations()
	if regs.ActiveClientID != testClientID || regs.Registrations[testClientID].PlanUsageEnabled {
		t.Fatalf("registrations = %+v", regs)
	}
	if st, err := InspectStatus(e.root); err != nil || st.State != StatePlanUsageDisabled {
		t.Fatalf("status = %+v %v", st, err)
	}

	e.fake.set(func(f *oauthFake) { f.scope = strings.Join(DefaultScopes, " ") })
	res = e.login()
	q := e.launcher.opened[1]
	if q.Get("client_id") != testClientID || q.Get("prompt") != "consent" || q.Has("agent_name_hint") {
		t.Fatalf("consent query = %v", q)
	}
	if res != (LoginResult{ClientID: testClientID, Email: testEmail, Backend: credentialbackend.BackendKeyring}) {
		t.Fatalf("result = %+v", res)
	}
	if !e.registrations().Registrations[testClientID].PlanUsageEnabled {
		t.Fatal("plan usage not enabled after consent")
	}
}

func TestLoginTypedErrors(t *testing.T) {
	t.Run("key unavailable", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.kr.fail = true
		_, err := Login(context.Background(), e.loginOptions())
		if !errors.Is(err, ErrKeyUnavailable) || errors.Is(err, oauthlogin.ErrAuthorizationFailed) {
			t.Fatalf("err = %v", err)
		}
		if len(e.launcher.opened) != 0 {
			t.Fatal("browser launched despite unavailable key")
		}
		if _, err := os.Stat(filepath.Join(e.root, backendConfig(nil).MarkerFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backend pinned: %v", err)
		}
		e.noRegistrations()
	})
	t.Run("invalid client", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.fake.tokenFn = func(url.Values) (int, []byte, http.Header) {
			return http.StatusUnauthorized, []byte(`{"error":"invalid_client","error_description":"SECRET-desc"}`), nil
		}
		_, err := Login(context.Background(), e.loginOptions())
		var oe *oauthError
		if !errors.Is(err, ErrInvalidClient) || !errors.As(err, &oe) || oe.StatusCode != http.StatusUnauthorized ||
			errors.Is(err, oauthlogin.ErrAuthorizationFailed) || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("err = %v", err)
		}
		e.noRegistrations()
	})
	t.Run("authorization error response", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.launcher.callback = func(q url.Values) url.Values {
			return url.Values{"state": {q.Get("state")}, "error": {"access_denied"}}
		}
		_, err := Login(context.Background(), e.loginOptions())
		var ae *oauthlogin.AuthorizationErrorResponse
		if !errors.As(err, &ae) || ae.Code != "access_denied" {
			t.Fatalf("err = %v", err)
		}
		if len(e.fake.tokenForms) != 0 {
			t.Fatal("token endpoint called")
		}
		e.noRegistrations()
	})
}

type launcherFunc func(context.Context, string) error

func (f launcherFunc) Open(ctx context.Context, raw string) error { return f(ctx, raw) }

// TestLoginOnBackendSelected pins the hook's placement: after custody is
// resolved, before the browser, outside .chatgpt-store.lock, and regardless of
// how authorization ends; never when preparation fails.
func TestLoginOnBackendSelected(t *testing.T) {
	// hooked returns options whose hook records the selection and proves the
	// store lock is free, and whose launcher runs open after checking the
	// hook already fired.
	hooked := func(t *testing.T, e *siwcEnv, open func(context.Context, string) error) (LoginOptions, *[]credentialbackend.Selection) {
		var got []credentialbackend.Selection
		opts := e.loginOptions()
		opts.CredentialStoreMode = credentialbackend.ModeFile
		opts.OnBackendSelected = func(sel credentialbackend.Selection) {
			got = append(got, sel)
			lockCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := withStoreLock(lockCtx, e.root, false, func(string, *os.Root) error { return nil }); err != nil {
				t.Errorf(".chatgpt-store.lock held during OnBackendSelected: %v", err)
			}
		}
		opts.Launcher = launcherFunc(func(ctx context.Context, raw string) error {
			if len(got) != 1 {
				t.Errorf("browser launched after %d OnBackendSelected calls, want 1", len(got))
			}
			return open(ctx, raw)
		})
		return opts, &got
	}
	want := credentialbackend.Selection{Backend: credentialbackend.BackendFile, NewlyPinned: true}

	t.Run("success", func(t *testing.T) {
		e := newSIWCEnv(t)
		opts, got := hooked(t, e, e.launcher.Open)
		res, err := Login(context.Background(), opts)
		if err != nil || res.Backend != credentialbackend.BackendFile || !res.NewlyPinned {
			t.Fatalf("Login = %+v, %v", res, err)
		}
		if len(*got) != 1 || (*got)[0] != want {
			t.Fatalf("selections = %+v, want [%+v]", *got, want)
		}
	})
	t.Run("launcher failure", func(t *testing.T) {
		e := newSIWCEnv(t)
		opts, got := hooked(t, e, func(context.Context, string) error { return oauthlogin.ErrBrowserLaunch })
		if _, err := Login(context.Background(), opts); err == nil {
			t.Fatal("Login succeeded despite launcher failure")
		}
		if len(*got) != 1 || (*got)[0] != want {
			t.Fatalf("selections = %+v, want [%+v]", *got, want)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		e := newSIWCEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		opts, got := hooked(t, e, func(context.Context, string) error { cancel(); return context.Canceled })
		if _, err := Login(ctx, opts); !errors.Is(err, context.Canceled) {
			t.Fatalf("Login err = %v, want context.Canceled", err)
		}
		if len(*got) != 1 || (*got)[0] != want {
			t.Fatalf("selections = %+v, want [%+v]", *got, want)
		}
	})
	t.Run("prepare failure", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.login() // pins the keyring backend
		opts, got := hooked(t, e, e.launcher.Open)
		if _, err := Login(context.Background(), opts); !errors.Is(err, ErrBackendConflict) {
			t.Fatalf("Login err = %v, want ErrBackendConflict", err)
		}
		if len(*got) != 0 {
			t.Fatalf("OnBackendSelected fired after a failed prepare: %+v", *got)
		}
	})
}

func TestLoginRejectsCallbackClientID(t *testing.T) {
	for name, id := range map[string]string{
		"missing":     "",
		"placeholder": DynamicRegistrationClientID,
		"too long":    strings.Repeat("a", credentialstore.MaxRecordKeyBytes+1),
		"non-vschar":  "app_\u00e9",
		"control":     "app\x01",
		"space":       " app",
	} {
		t.Run(name, func(t *testing.T) {
			e := newSIWCEnv(t)
			e.launcher.clientID = id
			_, err := Login(context.Background(), e.loginOptions())
			if !errors.Is(err, errCallbackClientID) {
				t.Fatalf("err = %v", err)
			}
			if e.fake.count(TokenEndpoint) != 0 {
				t.Fatal("token endpoint called")
			}
			e.noRegistrations()
		})
	}
}

func TestReauthRejectsIdentityChange(t *testing.T) {
	for name, mutate := range map[string]func(*siwcEnv){
		"client_id": func(e *siwcEnv) { e.launcher.clientID = "app_other_client" },
		"subject":   func(e *siwcEnv) { e.fake.set(func(f *oauthFake) { f.subject = "user-other" }) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newSIWCEnv(t)
			e.login()
			before, err := e.record(testClientID)
			if err != nil {
				t.Fatal(err)
			}
			regsBefore := e.readFile(registrationsFile)
			tokenCalls := e.fake.count(TokenEndpoint)
			mutate(e)
			_, err = Login(context.Background(), e.loginOptions())
			if !errors.Is(err, ErrIdentityMismatch) || errors.Is(err, oauthlogin.ErrAuthorizationFailed) {
				t.Fatalf("err = %v", err)
			}
			if name == "client_id" && e.fake.count(TokenEndpoint) != tokenCalls {
				t.Fatal("token endpoint called before client_id check")
			}
			after, err := e.record(testClientID)
			if err != nil || !after.Version.Equal(before.Version) || !bytes.Equal(after.Value, before.Value) {
				t.Fatal("stored tokens changed")
			}
			if !bytes.Equal(regsBefore, e.readFile(registrationsFile)) {
				t.Fatal("registrations changed")
			}
		})
	}
}

func TestLoginTokenExchangeRefusesRedirect(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		e := newSIWCEnv(t)
		e.fake.tokenFn = func(url.Values) (int, []byte, http.Header) {
			return code, nil, http.Header{"Location": {"https://evil.example/token"}}
		}
		_, err := Login(context.Background(), e.loginOptions())
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Fatalf("%d: err = %v", code, err)
		}
		if e.fake.count(TokenEndpoint) != 1 {
			t.Fatalf("%d: token requests = %d", code, e.fake.count(TokenEndpoint))
		}
		e.noRegistrations()
	}
}

func TestPostTokenForm(t *testing.T) {
	respond := func(status int, body string) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			return httpResponse(r, status, []byte(body), nil), nil
		})
	}
	ctx := context.Background()
	for name, tc := range map[string]struct {
		body string
		want time.Time
	}{
		"rfc3339": {`{"earliest_refresh_at":"2026-06-01T12:30:00Z"}`, testEpoch.Add(30 * time.Minute)},
		"int":     {`{"earliest_refresh_at":1780317000}`, time.Unix(1780317000, 0).UTC()},
		"float":   {`{"earliest_refresh_at":1780317000.5}`, time.Unix(1780317000, 5e8).UTC()},
		"null":    {`{"earliest_refresh_at":null}`, time.Time{}},
		"absent":  {`{}`, time.Time{}},
	} {
		tr, err := postTokenForm(ctx, respond(http.StatusOK, tc.body), url.Values{})
		if err != nil || !tr.EarliestRefreshAt.Equal(tc.want) {
			t.Errorf("%s: %v %v", name, tr.EarliestRefreshAt, err)
		}
	}
	for _, body := range []string{`{"earliest_refresh_at":"tomorrow"}`, `{"earliest_refresh_at":-1}`, `{"earliest_refresh_at":true}`, `not json`} {
		if _, err := postTokenForm(ctx, respond(http.StatusOK, body), url.Values{}); !errors.Is(err, errMalformedResponse) {
			t.Errorf("%s: err = %v", body, err)
		}
	}

	_, err := postTokenForm(ctx, respond(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"SECRET"}`), url.Values{})
	var oe *oauthError
	if !errors.As(err, &oe) || oe.Code != "invalid_grant" || oe.StatusCode != 400 || errors.Is(err, ErrInvalidClient) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("invalid_grant: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusBadRequest, `{"error":"SECRET-custom\nInjected"}`), url.Values{})
	if !errors.As(err, &oe) || oe.Code != "" || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("unknown code: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusBadRequest, `{"error":{"code":"refresh_token_expired","message":"SECRET"}}`), url.Values{})
	if !errors.As(err, &oe) || oe.Code != "refresh_token_expired" || oe.StatusCode != 400 || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("nested error.code: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusUnauthorized, `{"code":"invalid_client","message":"SECRET"}`), url.Values{})
	if !errors.Is(err, ErrInvalidClient) || !errors.As(err, &oe) || oe.Code != "invalid_client" || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("top-level code: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusBadRequest, `{"error":{},"code":"refresh_token_reused"}`), url.Values{})
	if !errors.As(err, &oe) || oe.Code != "refresh_token_reused" {
		t.Fatalf("empty error object + code: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusBadRequest, `{"error":{"code":"SECRET-nested"}}`), url.Values{})
	if !errors.As(err, &oe) || oe.Code != "" || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("unknown nested code: %v", err)
	}
	for _, raw := range []string{`{"error":{}}`, `{"error":123}`, `{"error":""}`} {
		_, err = postTokenForm(ctx, respond(http.StatusBadRequest, raw), url.Values{})
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
			t.Fatalf("%s: err = %v, want *StatusError", raw, err)
		}
	}
	_, err = postTokenForm(ctx, respond(http.StatusBadGateway, `<html>SECRET</html>`), url.Values{})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadGateway || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("502: %v", err)
	}
	_, err = postTokenForm(ctx, respond(http.StatusOK, `{"x":"`+strings.Repeat("a", maxOAuthBodyBytes)+`"}`), url.Values{})
	if !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
}

func TestParseScopes(t *testing.T) {
	got := parseScopes("openid  chatgpt.tokens.use.direct\tbad  email ")
	if !slices.Equal(got, []string{"openid", "email"}) {
		t.Fatalf("parseScopes = %q", got)
	}
	if planUsageEnabled(got) || !planUsageEnabled(parseScopes(strings.Join(DefaultScopes, " "))) {
		t.Fatal("planUsageEnabled")
	}
	if parseScopes("") != nil {
		t.Fatal("empty scope")
	}
}

func TestLogoutRevokesAndSignsOut(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	hostBefore := e.readFile(hostFile)
	res, err := Logout(context.Background(), e.logoutOptions())
	if err != nil || res != (LogoutResult{RevocationConfirmed: true, HadTokens: true, ClientID: testClientID}) {
		t.Fatalf("Logout = %+v %v", res, err)
	}
	if len(e.fake.revokeForms) != 1 {
		t.Fatalf("revocations = %d", len(e.fake.revokeForms))
	}
	form := e.fake.revokeForms[0]
	if form.Get("token") != "rt-SECRET-1" || form.Get("token_type_hint") != "refresh_token" || form.Get("client_id") != testClientID || len(form) != 3 {
		t.Fatalf("revocation form = %v", form)
	}
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
		t.Fatalf("tokens retained: %v", err)
	}
	regs := e.registrations()
	reg := regs.Registrations[testClientID]
	if regs.ActiveClientID != testClientID || !reg.SignedOut || reg.Subject != testSubject || reg.Email != testEmail ||
		!reg.PlanUsageEnabled || reg.Issuer != Issuer {
		t.Fatalf("registrations = %+v", regs)
	}
	if !bytes.Equal(hostBefore, e.readFile(hostFile)) {
		t.Fatal("host.json changed")
	}
	if st, err := InspectStatus(e.root); err != nil || st.State != StateSignedOut {
		t.Fatalf("status = %+v %v", st, err)
	}

	// Idempotent: nothing left to revoke or delete.
	regsBefore := e.readFile(registrationsFile)
	res, err = Logout(context.Background(), e.logoutOptions())
	if err != nil || res != (LogoutResult{ClientID: testClientID}) || len(e.fake.revokeForms) != 1 {
		t.Fatalf("second Logout = %+v %v", res, err)
	}
	if !bytes.Equal(regsBefore, e.readFile(registrationsFile)) {
		t.Fatal("second Logout rewrote registrations")
	}

	// Re-login after logout starts a fresh dynamic registration.
	if got := e.login(); got.ClientID != testClientID {
		t.Fatalf("re-login = %+v", got)
	}
	if e.registrations().Registrations[testClientID].SignedOut {
		t.Fatal("still signed out after re-login")
	}
}

func TestLoginAfterLogoutSwitchesAccounts(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	if _, err := Logout(context.Background(), e.logoutOptions()); err != nil {
		t.Fatalf("Logout: %v", err)
	}

	const secondClientID = "app_second_client"
	const secondSubject = "user-second"
	const secondEmail = "second@example.com"
	e.launcher.clientID = secondClientID
	e.fake.set(func(f *oauthFake) {
		f.subject = secondSubject
		f.email = secondEmail
	})
	res, err := Login(context.Background(), e.loginOptions())
	if err != nil {
		t.Fatalf("Login after logout: %v", err)
	}
	if res.ClientID != secondClientID || res.Email != secondEmail {
		t.Fatalf("result = %+v", res)
	}
	q := e.launcher.opened[len(e.launcher.opened)-1]
	if q.Get("client_id") != DynamicRegistrationClientID || q.Get("agent_name_hint") != AgentNameHint || q.Get("login_hint") != "" {
		t.Fatalf("authorize query = %v", q)
	}
	regs := e.registrations()
	if regs.ActiveClientID != secondClientID {
		t.Fatalf("ActiveClientID = %q", regs.ActiveClientID)
	}
	if prev := regs.Registrations[testClientID]; !prev.SignedOut || prev.Subject != testSubject {
		t.Fatalf("previous registration = %+v", prev)
	}
	if cur := regs.Registrations[secondClientID]; cur.SignedOut || cur.Subject != secondSubject || cur.Email != secondEmail {
		t.Fatalf("active registration = %+v", cur)
	}
	if st, err := InspectStatus(e.root); err != nil || st.State != StateActive || st.ClientID != secondClientID || st.Email != secondEmail {
		t.Fatalf("InspectStatus = %+v %v", st, err)
	}
	src, err := NewTokenSource(TokenSourceOptions{Root: e.root, Transport: e.fake, Keyring: e.kr, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	if tok, err := src.AccessToken(context.Background()); err != nil || tok != "at-SECRET-2" {
		t.Fatalf("AccessToken = %q %v", tok, err)
	}
}

func TestLogoutRetriesRevocation(t *testing.T) {
	for name, tc := range map[string]struct {
		statuses  []int
		confirmed bool
		attempts  int
	}{
		"recovers":   {[]int{500, 503, 200}, true, 3},
		"exhausted":  {[]int{500, 500, 500}, false, 3},
		"redirect":   {[]int{307}, false, 1},
		"permanent":  {[]int{308}, false, 1},
		"client err": {[]int{400}, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSIWCEnv(t)
			e.login()
			e.fake.set(func(f *oauthFake) { f.revokeStatus = tc.statuses })
			res, err := Logout(context.Background(), e.logoutOptions())
			if err != nil || res.RevocationConfirmed != tc.confirmed || !res.HadTokens {
				t.Fatalf("Logout = %+v %v", res, err)
			}
			if len(e.fake.revokeForms) != tc.attempts {
				t.Fatalf("attempts = %d", len(e.fake.revokeForms))
			}
			if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
				t.Fatalf("tokens retained: %v", err)
			}
			if !e.registrations().Registrations[testClientID].SignedOut {
				t.Fatal("not signed out")
			}
		})
	}
}

func TestLogoutRetriesRevocationNetworkErrors(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	e.fake.set(func(f *oauthFake) {
		// The hook runs under f.mu after the attempt is recorded.
		f.revokeHook = func(*http.Request) error {
			if len(f.revokeForms) <= 2 {
				return errors.New("connection reset")
			}
			return nil
		}
	})
	res, err := Logout(context.Background(), e.logoutOptions())
	if err != nil || !res.RevocationConfirmed || !res.HadTokens {
		t.Fatalf("Logout = %+v %v", res, err)
	}
	if len(e.fake.revokeForms) != 3 {
		t.Fatalf("attempts = %d", len(e.fake.revokeForms))
	}
}

// A lost or reset OS keyring entry leaves a record that no longer
// authenticates. The token source signs out, Logout still succeeds, and the
// next Login replaces the record.
func TestLostKeyringEntryRecovers(t *testing.T) {
	ctx := context.Background()
	newSource := func(e *siwcEnv) *TokenSource {
		s, err := NewTokenSource(TokenSourceOptions{Root: e.root, Transport: e.fake, Keyring: e.kr, Now: fixedNow})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	relogin := func(t *testing.T, e *siwcEnv, s *TokenSource) {
		t.Helper()
		if res := e.login(); res.ClientID != testClientID {
			t.Fatalf("re-login = %+v", res)
		}
		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-SECRET-2" {
			t.Fatalf("AccessToken after re-login = %q %v", tok, err)
		}
		if reg := e.registrations().Registrations[testClientID]; reg.SignedOut {
			t.Fatalf("registration = %+v", reg)
		}
	}

	t.Run("token source then logout", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.login()
		s := newSource(e)
		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-SECRET-1" {
			t.Fatalf("AccessToken = %q %v", tok, err)
		}
		e.kr.resetKeys(t)
		// The cached handle still holds the old key; the record no longer
		// authenticates for a newly opened one.
		if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrCorrupt) {
			t.Fatalf("record err = %v", err)
		}
		fresh := newSource(e)
		for _, src := range []*TokenSource{fresh, s} {
			if _, err := src.AccessToken(ctx); !errors.Is(err, ErrSignedOut) {
				t.Fatalf("AccessToken err = %v", err)
			}
		}
		if !e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("not signed out")
		}
		res, err := Logout(ctx, e.logoutOptions())
		if err != nil || res.HadTokens || res.RevocationConfirmed {
			t.Fatalf("Logout = %+v %v", res, err)
		}
		if !e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("Logout cleared signed_out")
		}
		if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
			t.Fatalf("corrupt record retained after Logout: %v", err)
		}
		relogin(t, e, s)
	})
	t.Run("logout first", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.login()
		e.kr.resetKeys(t)
		res, err := Logout(ctx, e.logoutOptions())
		if err != nil || res != (LogoutResult{ClientID: testClientID}) || len(e.fake.revokeForms) != 0 {
			t.Fatalf("Logout = %+v %v", res, err)
		}
		if !e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("not signed out")
		}
		if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
			t.Fatalf("corrupt record retained after Logout: %v", err)
		}
		relogin(t, e, newSource(e))
	})
	t.Run("corrupt plain file purged on logout", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.kr.fail = true
		loginOpts := e.loginOptions()
		loginOpts.CredentialStoreMode = credentialbackend.ModeFile
		if _, err := Login(ctx, loginOpts); err != nil {
			t.Fatalf("Login(file): %v", err)
		}
		plainDir := filepath.Join(e.root, backendConfig(nil).PlainDir)
		entries, err := os.ReadDir(plainDir)
		if err != nil {
			t.Fatal(err)
		}
		var credPaths []string
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), ".cred") {
				credPaths = append(credPaths, filepath.Join(plainDir, ent.Name()))
			}
		}
		if len(credPaths) != 1 {
			t.Fatalf("plain .cred files = %v, want 1", credPaths)
		}
		if err := os.WriteFile(credPaths[0], []byte("corrupt-plaintext-record"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrCorrupt) {
			t.Fatalf("record err = %v, want ErrCorrupt", err)
		}
		res, err := Logout(ctx, e.logoutOptions())
		if err != nil || res != (LogoutResult{ClientID: testClientID}) || len(e.fake.revokeForms) != 0 {
			t.Fatalf("Logout = %+v %v", res, err)
		}
		if !e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("not signed out")
		}
		if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
			t.Fatalf("record err after Logout = %v, want ErrNotFound", err)
		}
		if _, err := os.Stat(credPaths[0]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("corrupt plaintext file retained on disk: %v", err)
		}
	})
	t.Run("deleted keyring entry", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.login()
		e.kr.clearKeys(t)
		fresh := newSource(e)
		if _, err := fresh.AccessToken(ctx); !errors.Is(err, ErrSignedOut) || !errors.Is(err, credentialbackend.ErrKeyNotFound) {
			t.Fatalf("AccessToken err = %v, want ErrSignedOut + ErrKeyNotFound", err)
		}
		if !e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("not signed out after deleted keyring entry")
		}
		// Logout also recovers cleanly when called before AccessToken.
		e2 := newSIWCEnv(t)
		e2.login()
		e2.kr.clearKeys(t)
		res, err := Logout(ctx, e2.logoutOptions())
		if err != nil || res != (LogoutResult{ClientID: testClientID}) || len(e2.fake.revokeForms) != 0 {
			t.Fatalf("Logout = %+v %v", res, err)
		}
		if !e2.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("Logout did not sign out after deleted keyring entry")
		}
		relogin(t, e2, newSource(e2))
	})
	t.Run("refused keyring fails closed without signing out", func(t *testing.T) {
		e := newSIWCEnv(t)
		e.login()
		e.kr.fail = true
		fresh := newSource(e)
		if _, err := fresh.AccessToken(ctx); !errors.Is(err, ErrKeyUnavailable) || errors.Is(err, ErrSignedOut) || errors.Is(err, credentialbackend.ErrKeyNotFound) {
			t.Fatalf("AccessToken err = %v, want ErrKeyUnavailable only", err)
		}
		if _, err := Logout(ctx, e.logoutOptions()); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("Logout err = %v, want ErrKeyUnavailable", err)
		}
		if e.registrations().Registrations[testClientID].SignedOut {
			t.Fatal("refused keyring must not mark registration signed out")
		}
	})
}

// cancelingKeyring cancels the Login context on its first Get once armed, so
// the commit opens custody and then fails before storing tokens.
type cancelingKeyring struct {
	*spyKeyring
	armed  atomic.Bool
	cancel context.CancelFunc
}

func (k *cancelingKeyring) Get(service, account string) (string, error) {
	if k.armed.Load() {
		k.cancel()
	}
	return k.spyKeyring.Get(service, account)
}

// A first sign-in that fails while storing tokens leaves an active, signed-out
// registration: no orphaned tokens, an idempotent Logout, and a clean retry.
func TestInitialLoginStoreFailureLeavesSignedOutRegistration(t *testing.T) {
	e := newSIWCEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kr := &cancelingKeyring{spyKeyring: e.kr, cancel: cancel}
	e.fake.tokenFn = func(form url.Values) (int, []byte, http.Header) {
		kr.armed.Store(true)
		return http.StatusOK, e.fake.tokenBody(form.Get("client_id")), nil
	}
	opts := e.loginOptions()
	opts.Keyring = kr
	if _, err := Login(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("Login err = %v", err)
	}
	regs := e.registrations()
	reg := regs.Registrations[testClientID]
	if regs.ActiveClientID != testClientID || !reg.SignedOut || reg.Subject != testSubject {
		t.Fatalf("registrations = %+v", regs)
	}
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
		t.Fatalf("record err = %v", err)
	}
	s, err := NewTokenSource(TokenSourceOptions{Root: e.root, Transport: e.fake, Keyring: e.kr, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.AccessToken(context.Background()); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("AccessToken err = %v", err)
	}
	regsBefore := e.readFile(registrationsFile)
	res, err := Logout(context.Background(), e.logoutOptions())
	if err != nil || res != (LogoutResult{ClientID: testClientID}) || len(e.fake.revokeForms) != 0 {
		t.Fatalf("Logout = %+v %v", res, err)
	}
	if !bytes.Equal(regsBefore, e.readFile(registrationsFile)) {
		t.Fatal("Logout rewrote registrations")
	}
	e.fake.set(func(f *oauthFake) { f.tokenFn = nil })
	e.login()
	if tok, err := s.AccessToken(context.Background()); err != nil || tok != "at-SECRET-2" {
		t.Fatalf("AccessToken after retry = %q %v", tok, err)
	}
}

func TestLogoutCancellationStillCleansUp(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	hostBefore := e.readFile(hostFile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.fake.set(func(f *oauthFake) {
		f.revokeHook = func(*http.Request) error {
			cancel()
			return context.Canceled
		}
	})
	res, err := Logout(ctx, e.logoutOptions())
	if err != nil || res.RevocationConfirmed || !res.HadTokens {
		t.Fatalf("Logout = %+v %v", res, err)
	}
	if len(e.fake.revokeForms) != 1 {
		t.Fatalf("attempts after cancellation = %d", len(e.fake.revokeForms))
	}
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
		t.Fatalf("tokens retained: %v", err)
	}
	if !e.registrations().Registrations[testClientID].SignedOut {
		t.Fatal("not signed out")
	}
	if !bytes.Equal(hostBefore, e.readFile(hostFile)) {
		t.Fatal("host.json changed")
	}
}

func TestLogoutSharedRevocationBudget(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	e.fake.set(func(f *oauthFake) { f.revokeStatus = []int{500, 500, 500}; f.deadlines = nil })
	start := time.Now()
	if _, err := Logout(context.Background(), e.logoutOptions()); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	// Discovery plus three attempts all carry the one budget deadline.
	if len(e.fake.deadlines) != 4 {
		t.Fatalf("deadlines = %d", len(e.fake.deadlines))
	}
	for _, d := range e.fake.deadlines {
		if !d.Equal(e.fake.deadlines[0]) {
			t.Fatalf("deadlines differ: %v", e.fake.deadlines)
		}
	}
	if d := e.fake.deadlines[0]; d.Before(start.Add(revocationBudget)) || d.After(end.Add(revocationBudget)) {
		t.Fatalf("deadline %v outside [%v, %v] + budget", d, start, end)
	}
}

func TestLogoutBudgetExpiryStopsRetries(t *testing.T) {
	e := newSIWCEnv(t)
	e.login()
	e.fake.set(func(f *oauthFake) { f.revokeStatus = []int{500, 500, 500} })
	opts := e.logoutOptions()
	opts.revocationBackoff = func(int) time.Duration { return time.Hour }
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := Logout(ctx, opts)
	if err != nil || res.RevocationConfirmed || len(e.fake.revokeForms) != 1 {
		t.Fatalf("Logout = %+v %v (attempts %d)", res, err, len(e.fake.revokeForms))
	}
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
		t.Fatalf("tokens retained: %v", err)
	}
}

func TestLogoutNotEnrolled(t *testing.T) {
	e := newSIWCEnv(t)
	if res, err := Logout(context.Background(), e.logoutOptions()); err != nil || res != (LogoutResult{}) {
		t.Fatalf("missing root: %+v %v", res, err)
	}
	openRoot(t, e.root)
	if res, err := Logout(context.Background(), e.logoutOptions()); err != nil || res != (LogoutResult{}) {
		t.Fatalf("empty root: %+v %v", res, err)
	}
	if e.fake.count(DiscoveryURL) != 0 {
		t.Fatal("network used without enrollment")
	}
}
