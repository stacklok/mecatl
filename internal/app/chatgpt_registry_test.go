package app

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
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/zalando/go-keyring"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/llmresilience"
	"github.com/stacklok/mecatl/provider/openai"
)

// --- Offline Sign in with ChatGPT fixture -----------------------------------

const (
	chatGPTTestClientID = "app_chatgpt_registry_test"
	chatGPTTestSubject  = "user-chatgpt-registry"
	chatGPTTestJWKSURI  = "https://auth.openai.com/.well-known/jwks.json"
)

var chatGPTTestEpoch = time.Date(2036, time.March, 4, 5, 6, 7, 0, time.UTC)

var (
	chatGPTKeyOnce sync.Once
	chatGPTKey     *rsa.PrivateKey
)

func chatGPTSigningKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	chatGPTKeyOnce.Do(func() {
		var err error
		if chatGPTKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return chatGPTKey
}

// chatGPTClock is the shared mutable test clock for the TokenSource and login.
type chatGPTClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *chatGPTClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *chatGPTClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// chatGPTMemKeyring is an in-memory OS keyring. fail makes every call error;
// calls counts every Get/Set so tests can prove the keyring was never reached.
type chatGPTMemKeyring struct {
	mu     sync.Mutex
	values map[string]string
	fail   bool
	calls  atomic.Int32
}

func (k *chatGPTMemKeyring) Get(_, account string) (string, error) {
	k.calls.Add(1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return "", errors.New("spy keyring must not be reached")
	}
	v, ok := k.values[account]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return v, nil
}

func (k *chatGPTMemKeyring) Set(_, account, value string) error {
	k.calls.Add(1)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return errors.New("spy keyring must not be reached")
	}
	if k.values == nil {
		k.values = map[string]string{}
	}
	k.values[account] = value
	return nil
}

type chatGPTCapturedRequest struct {
	method string
	url    string
	header http.Header
	body   []byte
}

// chatGPTBackend serves auth.openai.com (discovery, JWKS, token) and the two
// allow-listed api.openai.com endpoints fully offline.
type chatGPTBackend struct {
	t     testing.TB
	clock *chatGPTClock

	mu          sync.Mutex
	nonce       string
	scope       string
	issued      int
	accessToken string
	// refreshFn, when set, answers refresh_token grants.
	refreshFn     func(n int) (int, string)
	refreshes     int
	modelsBody    string
	modelsStatus  int
	responsesFn   func(n int) (int, http.Header, string)
	responseCalls int
	models        []chatGPTCapturedRequest
	responses     []chatGPTCapturedRequest
}

func newChatGPTBackend(t testing.TB, clock *chatGPTClock) *chatGPTBackend {
	return &chatGPTBackend{t: t, clock: clock, scope: strings.Join(chatgpt.DefaultScopes, " "),
		modelsBody: `{"models":[{"slug":"gpt-5.4","visibility":"list"}]}`}
}

func (b *chatGPTBackend) set(fn func(*chatGPTBackend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn(b)
}

func (b *chatGPTBackend) snapshot() (models, responses []chatGPTCapturedRequest, refreshes int, token string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]chatGPTCapturedRequest(nil), b.models...), append([]chatGPTCapturedRequest(nil), b.responses...), b.refreshes, b.accessToken
}

func chatGPTJSON(t testing.TB, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func chatGPTHTTP(req *http.Request, status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

const chatGPTCompletedStream = "event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","sequence_number":0,"item_id":"msg","output_index":0,"content_index":0,"delta":"CHATGPT-DONE"}` + "\n\n" +
	"event: response.output_item.done\n" +
	`data: {"type":"response.output_item.done","sequence_number":1,"output_index":0,"item":{"id":"msg","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"CHATGPT-DONE","annotations":[]}]}}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","sequence_number":2,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"

func (b *chatGPTBackend) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	captured := chatGPTCapturedRequest{method: req.Method, url: req.URL.String(), header: req.Header.Clone(), body: body}
	key := chatGPTSigningKey(b.t)
	switch {
	case captured.url == chatgpt.DiscoveryURL:
		return chatGPTHTTP(req, http.StatusOK, nil, chatGPTJSON(b.t, map[string]any{
			"issuer": chatgpt.Issuer, "jwks_uri": chatGPTTestJWKSURI, "revocation_endpoint": "https://auth.openai.com/oauth/revoke",
		})), nil
	case captured.url == chatGPTTestJWKSURI:
		return chatGPTHTTP(req, http.StatusOK, nil, chatGPTJSON(b.t, map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})), nil
	case captured.url == "https://auth.openai.com/oauth/revoke":
		return chatGPTHTTP(req, http.StatusOK, nil, `{}`), nil
	case captured.url == chatgpt.TokenEndpoint:
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, err
		}
		return b.token(req, form, key), nil
	case req.Method == http.MethodGet && captured.url == chatgpt.APIBaseURL+"/models":
		b.models = append(b.models, captured)
		status := b.modelsStatus
		if status == 0 {
			status = http.StatusOK
		}
		return chatGPTHTTP(req, status, nil, b.modelsBody), nil
	case req.Method == http.MethodPost && captured.url == chatgpt.APIBaseURL+"/responses":
		b.responses = append(b.responses, captured)
		b.responseCalls++
		if b.responsesFn != nil {
			status, header, payload := b.responsesFn(b.responseCalls)
			return chatGPTHTTP(req, status, header, payload), nil
		}
		return chatGPTHTTP(req, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}}, chatGPTCompletedStream), nil
	default:
		b.t.Errorf("unexpected chatgpt backend request %s %s", req.Method, captured.url)
		return chatGPTHTTP(req, http.StatusNotFound, nil, `{}`), nil
	}
}

// token answers a grant; the caller holds b.mu.
func (b *chatGPTBackend) token(req *http.Request, form url.Values, key *rsa.PrivateKey) *http.Response {
	now := b.clock.Now()
	b.issued++
	access := fmt.Sprintf("chatgpt-access-%d", b.issued)
	switch form.Get("grant_type") {
	case "authorization_code":
		claims := jwt.MapClaims{
			"iss": chatgpt.Issuer, "aud": form.Get("client_id"), "sub": chatGPTTestSubject,
			"exp": now.Add(10 * time.Minute).Unix(), "iat": now.Unix(), "nonce": b.nonce, "email": "user@example.com",
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		idToken, err := tok.SignedString(key)
		if err != nil {
			b.t.Fatal(err)
		}
		b.accessToken = access
		return chatGPTHTTP(req, http.StatusOK, nil, chatGPTJSON(b.t, map[string]any{
			"access_token": access, "refresh_token": fmt.Sprintf("chatgpt-refresh-%d", b.issued), "id_token": idToken,
			"token_type": "bearer", "expires_in": 3600, "scope": b.scope,
		}))
	case "refresh_token":
		b.refreshes++
		if b.refreshFn != nil {
			if status, payload := b.refreshFn(b.refreshes); status != http.StatusOK {
				return chatGPTHTTP(req, status, nil, payload)
			}
		}
		b.accessToken = access
		return chatGPTHTTP(req, http.StatusOK, nil, chatGPTJSON(b.t, map[string]any{
			"access_token": access, "token_type": "bearer", "expires_in": 3600,
		}))
	default:
		b.t.Errorf("unexpected grant %q", form.Get("grant_type"))
		return chatGPTHTTP(req, http.StatusBadRequest, nil, `{"error":"unsupported_grant_type"}`)
	}
}

// chatGPTLauncher plays the browser against the real loopback callback.
type chatGPTLauncher struct{ backend *chatGPTBackend }

func (l chatGPTLauncher) Open(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	q := u.Query()
	l.backend.set(func(b *chatGPTBackend) { b.nonce = q.Get("nonce") })
	params := url.Values{"state": {q.Get("state")}, "code": {"auth-code"}, "iss": {chatgpt.Issuer}, "client_id": {chatGPTTestClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q.Get("redirect_uri")+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// chatGPTFixture is one isolated SIWC store root plus its offline backend.
type chatGPTFixture struct {
	t       testing.TB
	root    string
	clock   *chatGPTClock
	keyring *chatGPTMemKeyring
	backend *chatGPTBackend
}

func newChatGPTFixture(t testing.TB) *chatGPTFixture {
	t.Helper()
	clock := &chatGPTClock{now: chatGPTTestEpoch}
	return &chatGPTFixture{t: t, root: filepath.Join(t.TempDir(), "mecatl", "chatgpt"), clock: clock,
		keyring: &chatGPTMemKeyring{}, backend: newChatGPTBackend(t, clock)}
}

// login runs the real chatgpt.Login into the fixture root. A grant without the
// plan-usage scope returns ErrPlanUsageNotEnabled and is tolerated when
// allowPlanDisabled is set.
func (f *chatGPTFixture) login(allowPlanDisabled bool) {
	f.t.Helper()
	_, err := chatgpt.Login(context.Background(), chatgpt.LoginOptions{
		Root: f.root, CredentialStoreMode: credentialbackend.ModeKeyring, Launcher: chatGPTLauncher{backend: f.backend},
		Transport: f.backend, Keyring: f.keyring, Now: f.clock.Now,
	})
	if err != nil && (!allowPlanDisabled || !errors.Is(err, chatgpt.ErrPlanUsageNotEnabled)) {
		f.t.Fatalf("chatgpt.Login: %v", err)
	}
}

func (f *chatGPTFixture) logout() {
	f.t.Helper()
	if _, err := chatgpt.Logout(context.Background(), chatgpt.LogoutOptions{
		Root: f.root, Transport: f.backend, Keyring: f.keyring, Now: f.clock.Now,
	}); err != nil {
		f.t.Fatalf("chatgpt.Logout: %v", err)
	}
}

// enroll puts the root in state: "active", "signed_out", or "plan_disabled".
func (f *chatGPTFixture) enroll(state string) {
	f.t.Helper()
	switch state {
	case "active":
		f.login(false)
	case "signed_out":
		f.login(false)
		f.logout()
	case "plan_disabled":
		f.backend.set(func(b *chatGPTBackend) { b.scope = "openid profile email offline_access resource.invoke" })
		f.login(true)
		f.backend.set(func(b *chatGPTBackend) { b.scope = strings.Join(chatgpt.DefaultScopes, " ") })
	default:
		f.t.Fatalf("unknown state %q", state)
	}
}

func (f *chatGPTFixture) config(cfg Config) Config {
	cfg.ChatGPTRoot = f.root
	cfg.chatGPTTransport = f.backend
	cfg.chatGPTKeyring = f.keyring
	cfg.chatGPTNow = f.clock.Now
	return cfg
}

// --- Registry tests ---------------------------------------------------------

// TestChatGPTUnconfiguredRootOmitsEntry proves an empty root, a missing root,
// and a root without registrations.json register nothing and never reach the
// keyring, even with a real registration planted elsewhere.
func TestChatGPTUnconfiguredRootOmitsEntry(t *testing.T) {
	planted := newChatGPTFixture(t)
	planted.enroll("active")
	spy := &chatGPTMemKeyring{fail: true}
	emptyRoot := filepath.Join(t.TempDir(), "chatgpt")
	if err := os.Mkdir(emptyRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{
		"unconfigured": "",
		"missing root": filepath.Join(t.TempDir(), "absent", "chatgpt"),
		"empty root":   emptyRoot,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{Model: "gpt-5.4", ChatGPTRoot: root, chatGPTKeyring: spy, chatGPTTransport: planted.backend}
			if ChatGPTAvailable(cfg) {
				t.Fatal("ChatGPTAvailable = true without a registration")
			}
			reg, err := buildProviderRegistry(cfg, fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-api"}))
			if err != nil {
				t.Fatalf("buildProviderRegistry: %v", err)
			}
			defer reg.Close()
			if _, ok := reg.Lookup(providerChatGPT); ok {
				t.Fatal("chatgpt registered without a registration")
			}
		})
	}
	if got := spy.calls.Load(); got != 0 {
		t.Fatalf("spy keyring calls = %d, want 0", got)
	}
}

func TestChatGPTUnreadableRegistrationDegradesUnlessForcedOrSole(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(t *testing.T, f *chatGPTFixture)
	}{
		{
			name: "corrupt registrations.json",
			corrupt: func(t *testing.T, f *chatGPTFixture) {
				f.enroll("active")
				if err := os.WriteFile(filepath.Join(f.root, "registrations.json"), []byte("{not json"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unsafe root permissions",
			corrupt: func(t *testing.T, f *chatGPTFixture) {
				if err := os.MkdirAll(f.root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(f.root, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatGPTFixture(t)
			tc.corrupt(t, f)
			if ChatGPTAvailable(f.config(Config{})) {
				t.Fatal("ChatGPTAvailable = true for unreadable root")
			}

			diag := &toolhiveLevelDiag{}
			reg, err := buildProviderRegistry(f.config(Config{Model: "gpt-5.4", Diagnostics: diag}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-api"}))
			if err != nil {
				t.Fatalf("beside API key: buildProviderRegistry failed: %v", err)
			}
			defer reg.Close()
			if _, ok := reg.Lookup(providerChatGPT); ok {
				t.Fatal("chatgpt registered despite unreadable root")
			}
			if got := reg.Default(); got != providerOpenAI {
				t.Fatalf("Default = %q, want %q", got, providerOpenAI)
			}
			if !diag.hasAtLevel(port.LevelWarn, "chatgpt provider unavailable") {
				t.Fatal("missing LevelWarn diagnostic for unreadable chatgpt registration")
			}

			for name, env := range map[string]map[string]string{
				"forced": {"OPENAI_API_KEY": "sk-api"},
				"sole":   nil,
			} {
				cfg := Config{Model: "gpt-5.4"}
				if name == "forced" {
					cfg.DefaultProvider = providerChatGPT
				}
				_, err := buildProviderRegistry(f.config(cfg), fakeEnv(env))
				if err == nil || !strings.Contains(err.Error(), "chatgpt") {
					t.Fatalf("%s: error = %v, want chatgpt inspection failure", name, err)
				}
				resolveCfg := f.config(cfg)
				resolveCfg.Model = ""
				resolveCfg.DefaultModel = "gpt-5.4"
				resolveCfg.envDetector = fakeEnv(env)
				if _, _, err := ResolveDeploymentDefault(context.Background(), resolveCfg); err == nil || !strings.Contains(err.Error(), "chatgpt") {
					t.Fatalf("%s: ResolveDeploymentDefault error = %v, want chatgpt inspection failure", name, err)
				}
			}
		})
	}
}

// TestChatGPTDefaultPrecedence pins chatgpt in the subscription tier: below
// every API-key provider, above an intent-driven gateway, and never chosen
// automatically while excluded.
func TestChatGPTDefaultPrecedence(t *testing.T) {
	f := newChatGPTFixture(t)
	f.enroll("active")
	if !ChatGPTAvailable(f.config(Config{})) {
		t.Fatal("ChatGPTAvailable = false for an active registration")
	}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{nil, providerChatGPT},
		{map[string]string{"OPENAI_API_KEY": "sk"}, providerOpenAI},
		{map[string]string{"ANTHROPIC_API_KEY": "sk"}, providerAnthropic},
		{map[string]string{"OPENROUTER_API_KEY": "sk"}, providerOpenRouter},
	} {
		reg, err := buildProviderRegistry(f.config(Config{Model: "gpt-5.4"}), fakeEnv(tc.env))
		if err != nil {
			t.Fatalf("buildProviderRegistry(%v): %v", tc.env, err)
		}
		if got := reg.Default(); got != tc.want {
			t.Errorf("Default(%v) = %q, want %q", tc.env, got, tc.want)
		}
		reg.Close()
	}
	reg := &providerRegistry{entries: map[string]providerEntry{
		providerChatGPT:  {id: providerChatGPT, available: true},
		providerToolhive: {id: providerToolhive, available: true, intentDriven: true},
	}}
	if got := preferredDefaultProvider(reg); got != providerChatGPT {
		t.Errorf("chatgpt plus gateway default = %q, want chatgpt", got)
	}
	reg.entries[providerChatGPT] = providerEntry{id: providerChatGPT, available: true, excludeFromAutoDefault: true}
	if got := preferredDefaultProvider(reg); got != providerToolhive {
		t.Errorf("excluded chatgpt plus gateway default = %q, want toolhive", got)
	}
	delete(reg.entries, providerToolhive)
	if got := preferredDefaultProvider(reg); got != "" {
		t.Errorf("sole excluded chatgpt default = %q, want none", got)
	}
}

// TestChatGPTExcludedStates covers signed-out and plan-usage-disabled
// registrations: registered and excluded beside an API-key provider, fatal and
// actionable when forced or sole, with startup inspection never reaching the
// keyring.
func TestChatGPTExcludedStates(t *testing.T) {
	for _, state := range []string{"signed_out", "plan_disabled"} {
		t.Run(state, func(t *testing.T) {
			f := newChatGPTFixture(t)
			f.enroll(state)
			f.keyring.calls.Store(0)

			reg, err := buildProviderRegistry(f.config(Config{Model: "gpt-5.4"}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
			if err != nil {
				t.Fatalf("beside API key: %v", err)
			}
			entry, ok := reg.Lookup(providerChatGPT)
			if !ok || !entry.excludeFromAutoDefault || reg.Default() != providerOpenAI {
				t.Fatalf("chatgpt registered=%t excluded=%t default=%q", ok, entry.excludeFromAutoDefault, reg.Default())
			}
			reg.Close()

			for name, cfg := range map[string]Config{
				"forced": {Model: "gpt-5.4", DefaultProvider: providerChatGPT},
				"sole":   {Model: "gpt-5.4"},
			} {
				env := map[string]string{"OPENAI_API_KEY": "sk"}
				if name == "sole" {
					env = nil
				}
				_, err := buildProviderRegistry(f.config(cfg), fakeEnv(env))
				if err == nil || !strings.Contains(err.Error(), chatGPTLoginHint) {
					t.Fatalf("%s: error = %v, want %q", name, err, chatGPTLoginHint)
				}
				resolveCfg := f.config(cfg)
				resolveCfg.Model = ""
				resolveCfg.DefaultModel = "gpt-5.4"
				resolveCfg.envDetector = fakeEnv(env)
				if _, _, err := ResolveDeploymentDefault(context.Background(), resolveCfg); err == nil || !strings.Contains(err.Error(), chatGPTLoginHint) {
					t.Fatalf("%s: ResolveDeploymentDefault error = %v, want %q", name, err, chatGPTLoginHint)
				}
			}
			if got := f.keyring.calls.Load(); got != 0 {
				t.Fatalf("startup inspection reached the keyring %d times", got)
			}
		})
	}
}

// TestChatGPTPromptCacheDisabled pins the one-source breakpoint suppression:
// construction and projection agree, and openai is unaffected.
func TestChatGPTPromptCacheDisabled(t *testing.T) {
	f := newChatGPTFixture(t)
	f.enroll("active")
	cfg := f.config(Config{Model: "gpt-5.4"})
	reg, err := buildProviderRegistry(cfg, fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	entry, _ := reg.Lookup(providerChatGPT)
	if !entry.promptCacheBreakpointsDisabled || !entry.entitledInventory || entry.statusHints == nil {
		t.Fatalf("chatgpt entry flags = %+v", entry)
	}
	if promptCachedFor(reg, cfg, providerChatGPT, "gpt-5.4") {
		t.Error("promptCachedFor(chatgpt) = true")
	}
	if got := promptCacheSource(reg, cfg, providerChatGPT); got != "none: disabled for this endpoint" {
		t.Errorf("promptCacheSource(chatgpt) = %q", got)
	}
	if !promptCachedFor(reg, cfg, providerOpenAI, "gpt-5.4") {
		t.Error("promptCachedFor(openai) = false")
	}
}

type chatGPTNetErr struct{}

func (chatGPTNetErr) Error() string   { return "dial tcp: connection refused" }
func (chatGPTNetErr) Timeout() bool   { return false }
func (chatGPTNetErr) Temporary() bool { return true }

func TestChatGPTRemediationClassification(t *testing.T) {
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: chatgpt.APIBaseURL + "/responses", Err: err} }
	for _, err := range []error{
		chatgpt.ErrNotEnrolled, chatgpt.ErrSignedOut, chatgpt.ErrPlanUsageNotEnabled, chatgpt.ErrInvalidClient,
		fmt.Errorf("chatgpt: %w: %w", chatgpt.ErrSignedOut, chatgpt.ErrIdentityMismatch), chatgpt.ErrStateInvalid,
		chatgpt.ErrKeyUnavailable, chatgpt.ErrBackendConflict, chatgpt.ErrSecretServiceDetection,
		chatgpt.ErrRefusedRequest, chatgpt.ErrRedirectRefused,
		&chatgpt.StatusError{Code: http.StatusUnauthorized}, &chatgpt.StatusError{Code: http.StatusForbidden},
	} {
		got := classifyChatGPTError(wrap(err))
		if !errors.Is(got, llmresilience.ErrCredentials) || !errors.Is(got, err) || !chatgpt.ClassifyError(wrap(err)).IsAuth() {
			t.Errorf("%v: classified %v, want ErrCredentials wrapping the cause", err, got)
		}
		if strings.Contains(got.Error(), "network") || !strings.HasPrefix(got.Error(), "chatgpt ") {
			t.Errorf("%v: message %q is not harness-authored guidance", err, got.Error())
		}
		if llmresilience.DefaultDisposition(got) != session.RetryDispositionPermanent {
			t.Errorf("%v: disposition not permanent", err)
		}
	}
	if got := classifyChatGPTError(wrap(chatgpt.ErrKeyUnavailable)); !strings.Contains(got.Error(), "--credential-store=file") {
		t.Errorf("key-unavailable guidance = %q", got.Error())
	}
	transient := classifyChatGPTError(wrap(fmt.Errorf("%w: %w", chatgpt.ErrTransientRefresh, &chatgpt.StatusError{Code: http.StatusUnauthorized})))
	if llmresilience.DefaultDisposition(transient) != session.RetryDispositionRetryable || errors.Is(transient, llmresilience.ErrCredentials) {
		t.Errorf("transient refresh classified %v", transient)
	}
	for _, err := range []error{wrap(chatGPTNetErr{}), &chatgpt.StatusError{Code: http.StatusInternalServerError}, errors.New("other")} {
		if got := classifyChatGPTError(err); got != err || chatgpt.ClassifyError(err).IsAuth() {
			t.Errorf("%v: rewritten to %v, want untouched", err, got)
		}
	}
	var netErr net.Error
	if !errors.As(wrap(chatGPTNetErr{}), &netErr) {
		t.Fatal("fixture is not a net.Error")
	}
}

func TestChatGPTListerTransientRefreshStatusErrorIsUnreachable(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			f := newChatGPTFixture(t)
			f.enroll("active")
			// Expire the access token so ListModels must refresh first.
			f.clock.advance(2 * time.Hour)
			f.backend.set(func(b *chatGPTBackend) {
				b.refreshFn = func(int) (int, string) {
					return code, "<html>waf challenge</html>"
				}
			})

			reg, err := buildProviderRegistry(f.config(Config{Model: "gpt-5.4"}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
			if err != nil {
				t.Fatalf("buildProviderRegistry: %v", err)
			}
			defer reg.Close()
			entry, ok := reg.Lookup(providerChatGPT)
			if !ok {
				t.Fatal("chatgpt not registered")
			}

			_, err = entry.lister.ListModels(context.Background())
			if !errors.Is(err, chatgpt.ErrTransientRefresh) {
				t.Fatalf("ListModels error = %v, want ErrTransientRefresh", err)
			}
			if got := classifyLiveListError(err); got != statusUnreachable {
				t.Fatalf("classifyLiveListError = %q, want %q", got, statusUnreachable)
			}

			// When chatgpt is the default with no explicit model, bootstrap must
			// report unreachable, not unauthorized / re-login.
			_, err = buildProviderRegistry(f.config(Config{}), fakeEnv(nil))
			if err == nil || !strings.Contains(err.Error(), "unreachable") || strings.Contains(err.Error(), "unauthorized") {
				t.Fatalf("bootstrap error = %v, want unreachable (not unauthorized)", err)
			}
		})
	}
}

// chatGPTProvider returns the registered chatgpt provider over an active
// fixture with the given retry budget.
func chatGPTProvider(t *testing.T, f *chatGPTFixture, cfg Config) (*providerRegistry, port.LLMProvider) {
	t.Helper()
	cfg.Model = "gpt-5.4"
	reg, err := buildProviderRegistry(f.config(cfg), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
	if err != nil {
		t.Fatalf("buildProviderRegistry: %v", err)
	}
	t.Cleanup(reg.Close)
	entry, ok := reg.Lookup(providerChatGPT)
	if !ok {
		t.Fatal("chatgpt not registered")
	}
	return reg, entry.provider
}

// streamChatGPT runs one request and returns its text, failed attempt count,
// and error.
func streamChatGPT(t *testing.T, provider port.LLMProvider) (string, int, error) {
	t.Helper()
	var failed atomic.Int32
	ctx := port.WithAttemptObserver(context.Background(), func(session.NetworkAttemptPayload) { failed.Add(1) })
	stream, err := provider.Stream(ctx, port.LLMRequest{Model: "gpt-5.4", Messages: []session.Message{session.NewUserMessage("hi")}})
	if err != nil {
		return "", int(failed.Load()), err
	}
	var text strings.Builder
	for chunk, streamErr := range stream {
		if streamErr != nil {
			return text.String(), int(failed.Load()), streamErr
		}
		text.WriteString(chunk.Text)
	}
	return text.String(), int(failed.Load()), nil
}

func assertPermanentChatGPTFailure(t *testing.T, provider port.LLMProvider, calls int, want string) {
	t.Helper()
	for range calls {
		_, failed, err := streamChatGPT(t, provider)
		var breaker *llmresilience.BreakerError
		if errors.As(err, &breaker) {
			t.Fatalf("permanent chatgpt failure opened the breaker: %v", err)
		}
		if !errors.Is(err, llmresilience.ErrCredentials) || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want ErrCredentials containing %q", err, want)
		}
		if failed != 1 {
			t.Fatalf("failed attempts = %d, want 1", failed)
		}
	}
}

// TestChatGPTPolicyRefusalFailsOnce pins policy and redirect refusals through
// the real http.Client.Do path: one attempt, ErrCredentials, breaker-neutral,
// and the real lister projects unauthorized rather than unreachable.
func TestChatGPTPolicyRefusalFailsOnce(t *testing.T) {
	f := newChatGPTFixture(t)
	f.enroll("active")
	cfg := f.config(Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 2})
	source, err := chatgpt.NewTokenSource(chatgpt.TokenSourceOptions{Root: f.root, Transport: f.backend, Keyring: f.keyring, Now: f.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	policy, err := chatgpt.NewRequestPolicy(source, f.backend)
	if err != nil {
		t.Fatal(err)
	}
	refused := newOpenAICompatEntryWith(cfg, providerChatGPT, "policy-owned", "https://api.openai.com/v2", chatGPTCompatOptions,
		openai.WithHTTPClient(policy.HTTPClientWithFinalTransport(withSessionCorrelationTransport)))
	assertPermanentChatGPTFailure(t, refused.provider, 3, "refused")

	f.backend.set(func(b *chatGPTBackend) {
		b.responsesFn = func(int) (int, http.Header, string) {
			return http.StatusTemporaryRedirect, http.Header{"Location": {"https://evil.example/v1/responses"}}, ""
		}
		b.modelsStatus = http.StatusFound
	})
	reg, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 2})
	assertPermanentChatGPTFailure(t, provider, 3, "refused")
	_, responses, _, _ := f.backend.snapshot()
	if len(responses) != 3 {
		t.Fatalf("redirected /v1/responses calls = %d, want 3 (one per request, no retries)", len(responses))
	}
	entry, _ := reg.Lookup(providerChatGPT)
	if _, err := entry.lister.ListModels(context.Background()); classifyLiveListError(err) != statusUnauthorized || !errors.Is(err, chatgpt.ErrRedirectRefused) {
		t.Fatalf("redirected listing error = %v (%s), want unauthorized", err, classifyLiveListError(err))
	}
}

func TestChatGPTTransientRefreshRetries(t *testing.T) {
	f := newChatGPTFixture(t)
	f.enroll("active")
	f.backend.set(func(b *chatGPTBackend) {
		b.refreshFn = func(n int) (int, string) {
			if n == 1 {
				return http.StatusInternalServerError, `{"error":"server_error"}`
			}
			return http.StatusOK, ""
		}
	})
	_, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3})
	f.clock.advance(2 * time.Hour) // access token expired, refresh token valid
	text, failed, err := streamChatGPT(t, provider)
	if err != nil || text != "CHATGPT-DONE" {
		t.Fatalf("stream = %q, %v; want success after a transient refresh failure", text, err)
	}
	_, responses, refreshes, token := f.backend.snapshot()
	if failed != 1 || refreshes != 2 || len(responses) != 1 {
		t.Fatalf("failed attempts=%d refreshes=%d responses=%d, want 1/2/1", failed, refreshes, len(responses))
	}
	if got := responses[0].header.Get("Authorization"); got != "Bearer "+token {
		t.Fatalf("Authorization = %q, want the refreshed token", got)
	}
}

func TestChatGPTTerminalRefreshSignsOut(t *testing.T) {
	f := newChatGPTFixture(t)
	f.enroll("active")
	f.backend.set(func(b *chatGPTBackend) {
		b.refreshFn = func(int) (int, string) { return http.StatusBadRequest, `{"error":"invalid_grant"}` }
	})
	reg, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 1})
	f.clock.advance(2 * time.Hour)
	assertPermanentChatGPTFailure(t, provider, 1, chatGPTLoginHint)
	// The registration is now signed out: later calls fail locally, still once
	// and breaker-neutral, without another refresh.
	assertPermanentChatGPTFailure(t, provider, 2, "signed out")
	if _, responses, refreshes, _ := f.backend.snapshot(); refreshes != 1 || len(responses) != 0 {
		t.Fatalf("refreshes=%d responses=%d, want 1/0", refreshes, len(responses))
	}
	status, err := chatgpt.InspectStatus(f.root)
	if err != nil || status.State != chatgpt.StateSignedOut {
		t.Fatalf("InspectStatus = %+v, %v; want signed out", status, err)
	}
	view, err := reg.discovery.request(context.Background(), providerChatGPT, discoveryPicker)
	if err != nil {
		t.Fatal(err)
	}
	got := findProviderStatus(providerStatusProto(reg, view), providerChatGPT)
	if got == nil || got.GetState() != statusUnauthorized || !strings.Contains(got.GetHint(), chatGPTLoginHint) {
		t.Fatalf("provider_status = %v, want unauthorized with login hint", got)
	}
}

// openFDsUnder counts this process's open descriptors on files under dir; the
// chatgpt TokenSource's cached credential store holds one until Close.
func openFDsUnder(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("descriptor accounting unavailable: %v", err)
	}
	n := 0
	for _, entry := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err == nil && strings.HasPrefix(target, dir+string(filepath.Separator)) {
			n++
		}
	}
	return n
}

// TestChatGPTRegistryClosesOnError proves Close is idempotent and nil-safe and
// that a registry-build failure after the TokenSource opened its store (here a
// failed default bootstrap) releases it.
func TestChatGPTRegistryClosesOnError(t *testing.T) {
	var closed atomic.Int32
	reg := &providerRegistry{closers: []func(){func() { closed.Add(1) }}}
	reg.Close()
	reg.Close()
	if closed.Load() != 1 {
		t.Fatalf("Close ran closers %d times, want once", closed.Load())
	}
	(*providerRegistry)(nil).Close()

	f := newChatGPTFixture(t)
	f.enroll("active")
	f.backend.set(func(b *chatGPTBackend) { b.modelsBody = `{"models":[]}` })
	_, err := buildProviderRegistry(f.config(Config{}), fakeEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "no picker-visible models") {
		t.Fatalf("bootstrap error = %v, want empty-inventory failure", err)
	}
	if models, _, _, _ := f.backend.snapshot(); len(models) != 1 {
		t.Fatalf("bootstrap /v1/models calls = %d, want 1 (store opened)", len(models))
	}
	if n := openFDsUnder(t, f.root); n != 0 {
		t.Fatalf("open store descriptors after failed build = %d, want 0 (TokenSource leaked)", n)
	}
}

func findProviderStatus[S interface {
	GetProviderId() string
}](statuses []S, pid string) S {
	var zero S
	for _, s := range statuses {
		if s.GetProviderId() == pid {
			return s
		}
	}
	return zero
}

// chatGPTBody decodes a captured /v1/responses body.
func chatGPTBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return body
}
