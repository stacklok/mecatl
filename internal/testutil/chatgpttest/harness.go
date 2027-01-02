package chatgpttest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/zalando/go-keyring"

	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

// Fixture identity and endpoints served by Harness.
const (
	ClientID      = "app_chatgpttest_client"
	Subject       = "user-chatgpttest"
	Email         = "user@example.com"
	JWKSURI       = "https://auth.openai.com/.well-known/jwks.json"
	RevocationURL = "https://auth.openai.com/api/accounts/oauth/revoke"
	// CompletedStream is the default /v1/responses SSE body; its text is
	// "CHATGPT-DONE".
	CompletedStream = "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","sequence_number":0,"item_id":"msg","output_index":0,"content_index":0,"delta":"CHATGPT-DONE"}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","sequence_number":1,"output_index":0,"item":{"id":"msg","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"CHATGPT-DONE","annotations":[]}]}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":2,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"
	// DefaultModelsBody lists one picker-visible model.
	DefaultModelsBody = `{"models":[{"slug":"gpt-5.4","visibility":"list"}]}`
)

// Epoch is the Harness clock's start time.
var Epoch = time.Date(2036, time.March, 4, 5, 6, 7, 0, time.UTC)

// ScopeWithoutPlanUsage is chatgpt.DefaultScopes with RequiredPlanUsageScope
// removed, for tests exercising the partial-enrollment re-consent flow.
var ScopeWithoutPlanUsage = strings.Join(slices.DeleteFunc(slices.Clone(chatgpt.DefaultScopes), func(s string) bool {
	return s == chatgpt.RequiredPlanUsageScope
}), " ")

// signingKey is the process-wide id_token signing key.
var signingKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// Clock is a mutable, concurrency-safe test clock.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a Clock reading t0.
func NewClock(t0 time.Time) *Clock { return &Clock{now: t0} }

// Now returns the current fixture time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// MemKeyring is an in-memory credentialbackend.Keyring. Fail makes every call
// return an error; Calls counts every Get and Set so a test can prove the
// keyring was never reached. Set Fail before the keyring is shared.
type MemKeyring struct {
	Fail bool

	mu     sync.Mutex
	values map[string]string
	calls  atomic.Int32
}

var _ credentialbackend.Keyring = (*MemKeyring)(nil)

// Calls reports how many Get and Set calls reached the keyring.
func (k *MemKeyring) Calls() int32 { return k.calls.Load() }

// ResetCalls zeroes the call counter.
func (k *MemKeyring) ResetCalls() { k.calls.Store(0) }

var errKeyringRefused = errors.New("chatgpttest: keyring refused")

// Get returns the stored value or keyring.ErrNotFound.
func (k *MemKeyring) Get(_, account string) (string, error) {
	k.calls.Add(1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Fail {
		return "", errKeyringRefused
	}
	v, ok := k.values[account]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

// Set stores value for account.
func (k *MemKeyring) Set(_, account, value string) error {
	k.calls.Add(1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Fail {
		return errKeyringRefused
	}
	if k.values == nil {
		k.values = map[string]string{}
	}
	k.values[account] = value
	return nil
}

// CapturedRequest is a copy of one request the Harness served.
type CapturedRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

// Knobs are the Harness's adjustable responses; change them with Harness.Set.
// Function knobs run under the Harness lock and must not call the Harness.
type Knobs struct {
	// ClientID is the client_id the authorization callback returns; empty
	// omits it, as a re-authorization callback may.
	ClientID string
	// Subject and Email are the id_token claims; an empty Email omits the claim.
	Subject, Email string
	// Scope is the granted scope string; omit chatgpt.RequiredPlanUsageScope
	// to make Login report chatgpt.ErrPlanUsageNotEnabled.
	Scope string
	// Callback, when set, replaces the callback query built from the
	// authorization query (see ErrorCallback).
	Callback func(authorize url.Values) url.Values
	// LaunchErr, when set, makes the Launcher fail without calling back.
	LaunchErr error

	// Refresh, when set, answers refresh_token grant n (1-based); a non-200
	// status returns body verbatim, 200 issues a fresh access token.
	Refresh func(n int) (status int, body string)
	// RevokeStatus answers revocation requests (0 means 200). chatgpt.Logout
	// retries 5xx with real backoff; a 4xx is unconfirmed at once.
	RevokeStatus int

	// ModelsStatus (0 means 200) and ModelsBody answer GET /v1/models.
	ModelsStatus int
	ModelsBody   string
	// Responses, when set, answers POST /v1/responses call n (1-based);
	// otherwise the call streams CompletedStream.
	Responses func(n int) (status int, header http.Header, body string)
}

// ErrorCallback returns a Knobs.Callback answering with an OAuth error.
func ErrorCallback(code, description string) func(url.Values) url.Values {
	return func(q url.Values) url.Values {
		v := url.Values{"state": {q.Get("state")}, "error": {code}}
		if description != "" {
			v.Set("error_description", description)
		}
		return v
	}
}

// Snapshot is what the Harness has observed so far.
type Snapshot struct {
	Models, Responses, Revocations []CapturedRequest
	// AuthorizeURLs are the authorization URLs the Launcher opened or
	// CompleteAuthorizeURL completed, in order.
	AuthorizeURLs []*url.URL
	Refreshes     int
	// AccessToken is the most recently issued access token.
	AccessToken string
}

// Harness is an offline Sign in with ChatGPT backend and store root. It is an
// http.RoundTripper serving auth.openai.com (discovery, JWKS, token,
// revocation) and the allow-listed api.openai.com endpoints; any other
// request fails the test.
type Harness struct {
	t testing.TB
	// Root is the isolated store root; tests may repoint it before use.
	Root    string
	Clock   *Clock
	Keyring *MemKeyring

	mu            sync.Mutex
	knobs         Knobs
	nonce         string
	issued        int
	responseCalls int
	seen          Snapshot
}

// New returns a Harness over a fresh root under t.TempDir.
func New(t testing.TB) *Harness {
	t.Helper()
	return &Harness{
		t: t, Root: filepath.Join(t.TempDir(), "mecatl", "chatgpt"), Clock: NewClock(Epoch), Keyring: &MemKeyring{},
		knobs: Knobs{
			ClientID: ClientID, Subject: Subject, Email: Email,
			Scope: strings.Join(chatgpt.DefaultScopes, " "), ModelsBody: DefaultModelsBody,
		},
	}
}

// Set adjusts the knobs under the Harness lock.
func (h *Harness) Set(fn func(*Knobs)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(&h.knobs)
}

// Snapshot returns a copy of everything observed so far.
func (h *Harness) Snapshot() Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.seen
	s.Models = append([]CapturedRequest(nil), s.Models...)
	s.Responses = append([]CapturedRequest(nil), s.Responses...)
	s.Revocations = append([]CapturedRequest(nil), s.Revocations...)
	s.AuthorizeURLs = append([]*url.URL(nil), s.AuthorizeURLs...)
	return s
}

// LoginOptions wires chatgpt.Login to the Harness with keyring custody.
func (h *Harness) LoginOptions() chatgpt.LoginOptions {
	return chatgpt.LoginOptions{
		Root: h.Root, CredentialStoreMode: credentialbackend.ModeKeyring, Launcher: h.Launcher(),
		Transport: h, Keyring: h.Keyring, Now: h.Clock.Now,
	}
}

// LogoutOptions wires chatgpt.Logout to the Harness.
func (h *Harness) LogoutOptions() chatgpt.LogoutOptions {
	return chatgpt.LogoutOptions{Root: h.Root, Transport: h, Keyring: h.Keyring, Now: h.Clock.Now}
}

// Enroll drives the real Login and Logout to put Root in state:
// StateActive, StateSignedOut, or StatePlanUsageDisabled.
func (h *Harness) Enroll(state chatgpt.EnrollmentState) {
	h.t.Helper()
	login := func(allowPlanDisabled bool) {
		h.t.Helper()
		_, err := chatgpt.Login(context.Background(), h.LoginOptions())
		if err != nil && (!allowPlanDisabled || !errors.Is(err, chatgpt.ErrPlanUsageNotEnabled)) {
			h.t.Fatalf("chatgpt.Login: %v", err)
		}
	}
	switch state {
	case chatgpt.StateActive:
		login(false)
	case chatgpt.StateSignedOut:
		login(false)
		if _, err := chatgpt.Logout(context.Background(), h.LogoutOptions()); err != nil {
			h.t.Fatalf("chatgpt.Logout: %v", err)
		}
	case chatgpt.StatePlanUsageDisabled:
		var scope string
		h.Set(func(k *Knobs) { scope, k.Scope = k.Scope, ScopeWithoutPlanUsage })
		login(true)
		h.Set(func(k *Knobs) { k.Scope = scope })
	default:
		h.t.Fatalf("chatgpttest: cannot enroll into state %q", state)
	}
}

// Launcher returns a browser that records each authorization URL and, unless
// Knobs.LaunchErr is set, completes it against the loopback callback.
func (h *Harness) Launcher() oauthlogin.BrowserLauncher { return launcher{h} }

type launcher struct{ h *Harness }

func (l launcher) Open(ctx context.Context, raw string) error {
	u, err := l.h.recordAuthorize(raw)
	if err != nil {
		return err
	}
	l.h.mu.Lock()
	launchErr := l.h.knobs.LaunchErr
	l.h.mu.Unlock()
	if launchErr != nil {
		return launchErr
	}
	return l.h.complete(ctx, u)
}

// CompleteAuthorizeURL plays the browser for rawURL (as written to
// LoginOptions.URLWriter by a no-browser login): it records the URL and
// calls its redirect_uri with the callback Knobs describe.
func (h *Harness) CompleteAuthorizeURL(ctx context.Context, rawURL string) error {
	u, err := h.recordAuthorize(rawURL)
	if err != nil {
		return err
	}
	return h.complete(ctx, u)
}

// NoBrowserWriter returns a URLWriter for a no-browser login that copies
// output to w (nil discards it) and completes each authorization URL it
// sees on its own line.
func (h *Harness) NoBrowserWriter(w io.Writer) io.Writer {
	if w == nil {
		w = io.Discard
	}
	return &noBrowserWriter{h: h, w: w}
}

type noBrowserWriter struct {
	h   *Harness
	w   io.Writer
	mu  sync.Mutex
	buf []byte
}

func (w *noBrowserWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	var lines []string
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, strings.TrimSpace(string(w.buf[:i])))
		w.buf = w.buf[i+1:]
	}
	w.mu.Unlock()
	for _, line := range lines {
		if strings.HasPrefix(line, chatgpt.AuthorizeEndpoint+"?") {
			if cerr := w.h.CompleteAuthorizeURL(context.Background(), line); cerr != nil {
				w.h.t.Errorf("chatgpttest: complete authorization URL: %v", cerr)
			}
		}
	}
	return n, err
}

func (h *Harness) recordAuthorize(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != chatgpt.AuthorizeEndpoint {
		return nil, fmt.Errorf("chatgpttest: authorization endpoint %q", got)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen.AuthorizeURLs = append(h.seen.AuthorizeURLs, u)
	return u, nil
}

// complete binds the id_token nonce and calls the loopback redirect_uri.
func (h *Harness) complete(ctx context.Context, u *url.URL) error {
	q := u.Query()
	h.mu.Lock()
	h.nonce = q.Get("nonce")
	params := url.Values{"state": {q.Get("state")}, "code": {"auth-code"}, "iss": {chatgpt.Issuer}}
	if h.knobs.ClientID != "" {
		params.Set("client_id", h.knobs.ClientID)
	}
	if h.knobs.Callback != nil {
		params = h.knobs.Callback(q)
	}
	h.mu.Unlock()
	port, err := loopbackCallbackPort(q.Get("redirect_uri"))
	if err != nil {
		return err
	}
	callbackURL := (&url.URL{
		Scheme:   "http",
		Host:     fmt.Sprintf("127.0.0.1:%d", port),
		Path:     "/auth/callback",
		RawQuery: params.Encode(),
	}).String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, callbackURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func loopbackCallbackPort(raw string) (uint16, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("chatgpttest: invalid redirect_uri %q: %w", raw, err)
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != "/auth/callback" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return 0, fmt.Errorf("chatgpttest: redirect_uri %q must target http://127.0.0.1:<port>/auth/callback", raw)
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("chatgpttest: redirect_uri %q has invalid port", raw)
	}
	return uint16(port), nil
}

// RoundTrip serves the fake auth.openai.com and api.openai.com endpoints.
func (h *Harness) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	captured := CapturedRequest{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone(), Body: body}
	switch {
	case captured.URL == chatgpt.DiscoveryURL:
		return respond(req, http.StatusOK, nil, h.json(map[string]any{
			"issuer": chatgpt.Issuer, "jwks_uri": JWKSURI, "revocation_endpoint": RevocationURL,
		})), nil
	case captured.URL == JWKSURI:
		pub := signingKey().PublicKey
		return respond(req, http.StatusOK, nil, h.json(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})), nil
	case req.Method == http.MethodPost && captured.URL == RevocationURL:
		h.seen.Revocations = append(h.seen.Revocations, captured)
		status := h.knobs.RevokeStatus
		if status == 0 {
			status = http.StatusOK
		}
		return respond(req, status, nil, `{}`), nil
	case req.Method == http.MethodPost && captured.URL == chatgpt.TokenEndpoint:
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		return h.token(req, form), nil
	case req.Method == http.MethodGet && captured.URL == chatgpt.APIBaseURL+"/models":
		h.seen.Models = append(h.seen.Models, captured)
		status := h.knobs.ModelsStatus
		if status == 0 {
			status = http.StatusOK
		}
		return respond(req, status, nil, h.knobs.ModelsBody), nil
	case req.Method == http.MethodPost && captured.URL == chatgpt.APIBaseURL+"/responses":
		h.seen.Responses = append(h.seen.Responses, captured)
		h.responseCalls++
		if h.knobs.Responses != nil {
			status, header, payload := h.knobs.Responses(h.responseCalls)
			return respond(req, status, header, payload), nil
		}
		return respond(req, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, CompletedStream), nil
	default:
		h.t.Errorf("chatgpttest: unexpected request %s %s", req.Method, captured.URL)
		return respond(req, http.StatusNotFound, nil, `{}`), nil
	}
}

// token answers a grant; the caller holds h.mu.
func (h *Harness) token(req *http.Request, form url.Values) *http.Response {
	now := h.Clock.Now()
	h.issued++
	access := fmt.Sprintf("chatgpt-access-%d", h.issued)
	switch form.Get("grant_type") {
	case "authorization_code":
		claims := jwt.MapClaims{
			"iss": chatgpt.Issuer, "aud": form.Get("client_id"), "sub": h.knobs.Subject,
			"exp": now.Add(10 * time.Minute).Unix(), "iat": now.Unix(), "nonce": h.nonce,
		}
		if h.knobs.Email != "" {
			claims["email"] = h.knobs.Email
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		idToken, err := tok.SignedString(signingKey())
		if err != nil {
			h.t.Errorf("chatgpttest: sign id_token: %v", err)
			return respond(req, http.StatusInternalServerError, nil, `{}`)
		}
		h.seen.AccessToken = access
		return respond(req, http.StatusOK, nil, h.json(map[string]any{
			"access_token": access, "refresh_token": fmt.Sprintf("chatgpt-refresh-%d", h.issued), "id_token": idToken,
			"token_type": "bearer", "expires_in": 3600, "scope": h.knobs.Scope,
		}))
	case "refresh_token":
		h.seen.Refreshes++
		if h.knobs.Refresh != nil {
			if status, payload := h.knobs.Refresh(h.seen.Refreshes); status != http.StatusOK {
				return respond(req, status, nil, payload)
			}
		}
		h.seen.AccessToken = access
		return respond(req, http.StatusOK, nil, h.json(map[string]any{
			"access_token": access, "token_type": "bearer", "expires_in": 3600,
		}))
	default:
		h.t.Errorf("chatgpttest: unexpected grant %q", form.Get("grant_type"))
		return respond(req, http.StatusBadRequest, nil, `{"error":"unsupported_grant_type"}`)
	}
}

func (h *Harness) json(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		h.t.Errorf("chatgpttest: marshal: %v", err)
	}
	return string(data)
}

func respond(req *http.Request, status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}
}
