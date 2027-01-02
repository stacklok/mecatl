//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

// LoginOptions configures Login.
type LoginOptions struct {
	// Root is the absolute, clean store root.
	Root string
	// CredentialStoreMode selects token custody; empty means
	// credentialbackend.ModeAuto (see credentialbackend.MaybeRunHelper for the
	// Linux host requirement).
	CredentialStoreMode credentialbackend.Mode
	// NoBrowser writes the authorization URL to URLWriter instead of
	// launching a browser. URLWriter is then required.
	NoBrowser bool
	URLWriter io.Writer
	// Launcher overrides the system browser launcher.
	Launcher oauthlogin.BrowserLauncher
	// CallbackPort binds the loopback callback to a fixed port; 0 is ephemeral.
	CallbackPort int
	// Transport carries OpenAI requests; nil uses http.DefaultTransport.
	Transport http.RoundTripper
	// Keyring overrides the OS keyring; nil uses it.
	Keyring credentialbackend.Keyring
	// Now overrides the clock; nil uses time.Now.
	Now func() time.Time
	// OnBackendSelected, when set, receives the resolved custody backend
	// after the store is prepared and before the browser interaction. It runs
	// outside .chatgpt-store.lock and fires even if authorization then fails.
	OnBackendSelected func(credentialbackend.Selection)
}

// LoginResult is the secret-free outcome of Login.
type LoginResult struct {
	ClientID    string
	Email       string
	Backend     credentialbackend.Backend
	NewlyPinned bool
}

// Login runs Sign in with ChatGPT: dynamic registration on first use or after
// sign-out, and re-authorization of an active saved client. .chatgpt-store.lock
// is held only before and after the browser interaction, never across it. A
// grant without RequiredPlanUsageScope is persisted and reported as
// ErrPlanUsageNotEnabled with a populated result; the next Login then requests
// consent.
func Login(ctx context.Context, opts LoginOptions) (LoginResult, error) {
	if opts.CredentialStoreMode == "" {
		opts.CredentialStoreMode = credentialbackend.ModeAuto
	}
	a := &loginAttempt{opts: opts, now: opts.Now}
	if a.now == nil {
		a.now = time.Now
	}
	runtime, err := oauthlogin.New(oauthlogin.Options{
		NoBrowser:    opts.NoBrowser,
		URLWriter:    opts.URLWriter,
		Launcher:     opts.Launcher,
		CallbackPath: loginCallbackPath,
		CallbackPort: opts.CallbackPort,
	})
	if err != nil {
		return LoginResult{}, fmt.Errorf("chatgpt: %w", err)
	}
	if err := withStoreLock(ctx, opts.Root, true, func(canonical string, root *os.Root) error {
		return a.prepare(ctx, canonical, root)
	}); err != nil {
		return LoginResult{}, err
	}
	if opts.OnBackendSelected != nil {
		opts.OnBackendSelected(a.selection)
	}
	if err := a.authorize(ctx, runtime); err != nil {
		return LoginResult{}, err
	}
	if err := a.exchange(ctx); err != nil {
		return LoginResult{}, err
	}
	if err := withStoreLock(ctx, opts.Root, false, func(canonical string, root *os.Root) error {
		return a.commit(ctx, canonical, root)
	}); err != nil {
		return LoginResult{}, err
	}
	result := LoginResult{
		ClientID:    a.clientID,
		Email:       a.email(),
		Backend:     a.selection.Backend,
		NewlyPinned: a.selection.NewlyPinned,
	}
	if !planUsageEnabled(a.bundle.scopes) {
		return result, ErrPlanUsageNotEnabled
	}
	return result, nil
}

// LogoutOptions configures Logout.
type LogoutOptions struct {
	// Root is the absolute, clean store root.
	Root string
	// Transport carries OpenAI requests; nil uses http.DefaultTransport.
	Transport http.RoundTripper
	// Keyring overrides the OS keyring; nil uses it.
	Keyring credentialbackend.Keyring
	// Now overrides the clock; nil uses time.Now.
	Now func() time.Time

	// revocationBackoff overrides the wait before retry attempt n (1-based).
	revocationBackoff func(attempt int) time.Duration
}

// LogoutResult is the secret-free outcome of Logout.
type LogoutResult struct {
	// RevocationConfirmed reports an HTTP 200 from the revocation endpoint.
	RevocationConfirmed bool
	// HadTokens reports that a stored refresh token was found.
	HadTokens bool
	ClientID  string
}

// Logout revokes the active refresh token (best effort, RFC 7009) and always
// removes local tokens, marking the registration signed out while retaining
// it and host.json. Local cleanup survives caller cancellation. Logout of a
// missing root or registration is a no-op.
func Logout(ctx context.Context, opts LogoutOptions) (LogoutResult, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	backoff := opts.revocationBackoff
	if backoff == nil {
		backoff = defaultRevocationBackoff
	}
	var result LogoutResult
	locked := false
	err := withStoreLock(ctx, opts.Root, false, func(canonical string, root *os.Root) error {
		locked = true
		regs, err := readRegistrations(root)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		active, ok := regs.active()
		if !ok {
			return nil
		}
		result.ClientID = active.ClientID
		key := []byte(active.ClientID)

		store, loaded, corrupt, err := openLogoutRecord(ctx, canonical, key, opts.Keyring)
		if err != nil {
			return err
		}
		if store != nil {
			defer func() { _ = store.Close() }()
		}
		if loaded == nil && !corrupt && active.SignedOut {
			return nil
		}
		if loaded != nil {
			if bundle, err := decodeTokenBundle(loaded.Value); err == nil {
				result.HadTokens = true
				result.RevocationConfirmed = revokeRefreshToken(ctx, opts.Transport, active.ClientID, bundle.refreshToken, backoff)
			}
		}

		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutCleanupTimeout)
		defer cancel()
		if err := deleteLogoutRecord(cleanCtx, store, key, loaded, corrupt); err != nil {
			return err
		}
		active.SignedOut = true
		active.UpdatedAt = now().UTC()
		regs.Registrations[active.ClientID] = active
		return writeRegistrations(root, regs)
	})
	if !locked && errors.Is(err, os.ErrNotExist) {
		// No root: nothing was ever enrolled.
		return LogoutResult{}, nil
	}
	if err != nil {
		return LogoutResult{}, err
	}
	return result, nil
}

// --- Package-internal caller surface ---

const (
	// loginCallbackPath is the loopback redirect path registered for SIWC.
	loginCallbackPath = "/auth/callback"
	// logoutCleanupTimeout bounds local token removal after revocation; it
	// runs detached from caller cancellation.
	logoutCleanupTimeout = 5 * time.Second
	// revocationAttempts bounds RFC 7009 attempts on network errors and 5xx.
	revocationAttempts = 3
	// maxExpiresIn keeps expires_in within time.Duration.
	maxExpiresIn = math.MaxInt64 / int64(time.Second)
)

// terminalRefreshErrors are the refresh-grant codes proving the stored refresh
// token can never succeed again.
var terminalRefreshErrors = []string{
	"invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired",
	"refresh_token_invalidated", "refresh_token_reused",
}

// oauthError is a token endpoint OAuth error response. Code is a known RFC
// code or empty when the server sent an unrecognized one.
type oauthError struct {
	Code       string
	StatusCode int
}

func (e *oauthError) Error() string {
	code := e.Code
	if code == "" {
		code = "unrecognized"
	}
	return "chatgpt: token request rejected: " + code + " (HTTP " + strconv.Itoa(e.StatusCode) + ")"
}

// Is maps invalid_client to ErrInvalidClient.
func (e *oauthError) Is(target error) bool {
	return target == ErrInvalidClient && e.Code == "invalid_client"
}

// flexTime decodes an RFC 3339 string or a Unix epoch number; null or absent
// is the zero time.
type flexTime struct{ time.Time }

func (t *flexTime) UnmarshalJSON(data []byte) error {
	var raw any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	switch v := raw.(type) {
	case nil:
		t.Time = time.Time{}
	case string:
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return errMalformedResponse
		}
		t.Time = parsed.UTC()
	case json.Number:
		f, err := v.Float64()
		// Bound to a sane epoch range so conversion cannot overflow.
		if err != nil || math.IsNaN(f) || f <= 0 || f > 1e12 {
			return errMalformedResponse
		}
		sec, frac := math.Modf(f)
		t.Time = time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC()
	default:
		return errMalformedResponse
	}
	return nil
}

// tokenResponse is a successful token endpoint response. Field presence is
// grant-specific, so callers validate what they require.
type tokenResponse struct {
	AccessToken       string   `json:"access_token"`
	RefreshToken      string   `json:"refresh_token"`
	IDToken           string   `json:"id_token"`
	TokenType         string   `json:"token_type"`
	ExpiresIn         *int64   `json:"expires_in"`
	Scope             string   `json:"scope"`
	EarliestRefreshAt flexTime `json:"earliest_refresh_at"`
}

// postTokenForm POSTs form to TokenEndpoint without following redirects. A
// non-200 response is an *oauthError when the body names an OAuth error code
// (errors.Is ErrInvalidClient for invalid_client) and a *StatusError
// otherwise.
func postTokenForm(ctx context.Context, transport http.RoundTripper, form url.Values) (tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, fmt.Errorf("chatgpt: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := newNoRedirectClient(transport, tokenTimeout).Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("chatgpt: token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if isRedirectStatus(resp.StatusCode) {
		return tokenResponse{}, fmt.Errorf("chatgpt: token redirect rejected: %w", &StatusError{Code: resp.StatusCode})
	}
	body, err := readBoundedBody(resp.Body, maxOAuthBodyBytes)
	if err != nil {
		return tokenResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		if code, ok := extractOAuthErrorCode(body); ok {
			return tokenResponse{}, &oauthError{Code: code, StatusCode: resp.StatusCode}
		}
		return tokenResponse{}, &StatusError{Code: resp.StatusCode}
	}
	var tr tokenResponse
	if json.Unmarshal(body, &tr) != nil {
		return tokenResponse{}, fmt.Errorf("chatgpt: token response: %w", errMalformedResponse)
	}
	return tr, nil
}

// parseScopes splits an RFC 6749 §3.3 scope string on ASCII space, dropping
// empty and non-NQCHAR tokens.
func parseScopes(raw string) []string {
	var out []string
	for _, s := range strings.Split(raw, " ") {
		if s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r >= 0x7F }) {
			out = append(out, s)
		}
	}
	return out
}

// planUsageEnabled reports whether scopes grant RequiredPlanUsageScope.
func planUsageEnabled(scopes []string) bool { return slices.Contains(scopes, RequiredPlanUsageScope) }

// loadRecord opens the pinned store and reads key. With no pin it returns a
// nil store; with no record a nil record. The caller closes a non-nil store.
func loadRecord(ctx context.Context, canonical string, key []byte, kr credentialbackend.Keyring) (credentialstore.Store, *credentialstore.Record, error) {
	store, _, err := credentialbackend.OpenExisting(ctx, canonical, backendConfig(kr))
	if errors.Is(err, credentialstore.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	rec, err := store.Get(ctx, key)
	switch {
	case errors.Is(err, credentialstore.ErrNotFound):
		return store, nil, nil
	case err != nil:
		_ = store.Close()
		return nil, nil, err
	}
	return store, &rec, nil
}

// --- File-private state and helpers ---

// errCallbackClientID reports a missing or unusable client_id on the initial
// registration callback.
var errCallbackClientID = errors.New("chatgpt: authorization callback client_id is missing or invalid")

// knownOAuthErrors are the RFC 6749 §5.2 and RFC 7009 codes, plus the SIWC
// terminal refresh codes, that oauthError keeps; any other server-supplied
// code is dropped so error strings never echo server text.
var knownOAuthErrors = []string{
	"invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
	"unsupported_grant_type", "invalid_scope", "access_denied", "server_error",
	"temporarily_unavailable", "unsupported_token_type",
	"invalid_refresh_token", "token_expired", "refresh_token_expired",
	"refresh_token_invalidated", "refresh_token_reused",
}

// extractOAuthErrorCode reads an OAuth error code from RFC 6749 {"error":"..."},
// OpenAI's nested {"error":{"code":"..."}}, or top-level {"code":"..."} bodies.
// ok reports that one of those shapes carried a non-empty code; code is
// non-empty only when it is in knownOAuthErrors.
func extractOAuthErrorCode(body []byte) (code string, ok bool) {
	var env struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
	}
	if json.Unmarshal(body, &env) != nil {
		return "", false
	}
	raw := ""
	if len(env.Error) > 0 {
		var s string
		if json.Unmarshal(env.Error, &s) == nil && s != "" {
			raw = s
		} else {
			var nested struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(env.Error, &nested) == nil && nested.Code != "" {
				raw = nested.Code
			}
		}
	}
	if raw == "" {
		raw = env.Code
	}
	if raw == "" {
		return "", false
	}
	if slices.Contains(knownOAuthErrors, raw) {
		return raw, true
	}
	return "", true
}

// randomToken returns 32 random bytes, base64url without padding.
func randomToken() string {
	var b [32]byte
	// crypto/rand.Read never returns an error (it aborts the program instead).
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// pkceChallenge is the RFC 7636 S256 challenge for verifier.
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// loginAttempt carries one Login's state across its unlocked and locked stages.
type loginAttempt struct {
	opts      LoginOptions
	now       func() time.Time
	hostID    string
	prior     registration
	returning bool
	selection credentialbackend.Selection

	state, nonce, verifier string
	callback               oauthlogin.Result
	redirectURI            string

	clientID string
	verified verifiedIDToken
	bundle   TokenBundle
}

// prepare runs under .chatgpt-store.lock before the browser: it ensures the
// host ID, reads any saved registration, and opens custody so key or backend
// failures surface before the operator is sent to a browser.
func (a *loginAttempt) prepare(ctx context.Context, canonical string, root *os.Root) error {
	hostID, err := ensureHostID(root)
	if err != nil {
		return err
	}
	a.hostID = hostID
	regs, err := readRegistrations(root)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if prior, ok := regs.active(); ok && !prior.SignedOut {
			a.prior, a.returning = prior, true
		}
	}
	store, selection, err := credentialbackend.ResolveAndOpen(ctx, canonical, a.opts.CredentialStoreMode, backendConfig(a.opts.Keyring))
	if err != nil {
		return err
	}
	a.selection = selection
	return store.Close()
}

// authorizeURL builds the SIWC authorization request for redirectURI.
func (a *loginAttempt) authorizeURL(redirectURI string) string {
	q := url.Values{
		"response_type":         {"code"},
		"ext_agent_host_id":     {a.hostID},
		"redirect_uri":          {redirectURI},
		"scope":                 {strings.Join(DefaultScopes, " ")},
		"state":                 {a.state},
		"nonce":                 {a.nonce},
		"code_challenge":        {pkceChallenge(a.verifier)},
		"code_challenge_method": {"S256"},
		"resource":              {APIBaseURL},
	}
	if a.returning {
		q.Set("client_id", a.prior.ClientID)
		if a.prior.Email != "" {
			q.Set("login_hint", a.prior.Email)
		}
		if !a.prior.PlanUsageEnabled {
			q.Set("prompt", "consent")
		}
	} else {
		q.Set("client_id", DynamicRegistrationClientID)
		q.Set("agent_name_hint", AgentNameHint)
	}
	return AuthorizeEndpoint + "?" + q.Encode()
}

// authorize runs the unlocked browser interaction and captures the callback.
// The closure returns nil on success so typed errors from later stages are
// never flattened by the runtime's error sanitization.
func (a *loginAttempt) authorize(ctx context.Context, runtime *oauthlogin.Runtime) error {
	a.state, a.nonce, a.verifier = randomToken(), randomToken(), randomToken()
	return runtime.Authorize(ctx, Issuer, func(authCtx context.Context, redirectURI string, present func(context.Context, string) (oauthlogin.Result, error)) error {
		res, err := present(authCtx, a.authorizeURL(redirectURI))
		if err != nil {
			return err
		}
		a.callback, a.redirectURI = res, redirectURI
		return nil
	})
}

// exchange validates the callback client_id, redeems the code, verifies the
// id_token, and builds the bundle. It runs unlocked and touches no state.
func (a *loginAttempt) exchange(ctx context.Context) error {
	if a.returning {
		if a.callback.ClientID != "" && a.callback.ClientID != a.prior.ClientID {
			return fmt.Errorf("chatgpt: authorization callback client_id differs from the registered client: %w", ErrIdentityMismatch)
		}
		a.clientID = a.prior.ClientID
	} else {
		if !validNewClientID(a.callback.ClientID) {
			return errCallbackClientID
		}
		a.clientID = a.callback.ClientID
	}
	resp, err := postTokenForm(ctx, a.opts.Transport, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {a.callback.Code},
		"redirect_uri":  {a.redirectURI},
		"client_id":     {a.clientID},
		"code_verifier": {a.verifier},
		"resource":      {APIBaseURL},
	})
	if err != nil {
		return err
	}
	if resp.AccessToken == "" || resp.RefreshToken == "" || resp.IDToken == "" ||
		!strings.EqualFold(resp.TokenType, "Bearer") ||
		resp.ExpiresIn == nil || *resp.ExpiresIn <= 0 || *resp.ExpiresIn > maxExpiresIn {
		return fmt.Errorf("chatgpt: token response: %w", errMalformedResponse)
	}
	now := a.now().UTC()
	a.verified, err = newIDTokenVerifier(a.opts.Transport, a.now).verifyIDToken(ctx, resp.IDToken, idTokenExpectations{
		ClientID: a.clientID, Nonce: a.nonce, ExpectedSubject: a.prior.Subject,
	})
	if err != nil {
		return err
	}
	a.bundle = TokenBundle{
		accessToken: resp.AccessToken, refreshToken: resp.RefreshToken, idToken: resp.IDToken, tokenType: "Bearer",
		expiresAt: now.Add(time.Duration(*resp.ExpiresIn) * time.Second), earliestRefreshAt: resp.EarliestRefreshAt.Time,
		scopes: parseScopes(resp.Scope), savedAt: now,
	}
	return nil
}

func (a *loginAttempt) email() string {
	if a.verified.Email != "" {
		return a.verified.Email
	}
	return a.prior.Email
}

// corruptReplacer is implemented by the file-backed stores, which alone can
// replace a record that no longer authenticates under the record lock.
type corruptReplacer interface {
	ReplaceCorrupt(context.Context, []byte, []byte) (credentialstore.Record, error)
}

// corruptDeleter is implemented by the file-backed stores, which alone can
// remove a record that no longer authenticates under the record lock.
type corruptDeleter interface {
	DeleteCorrupt(context.Context, []byte) error
}

// commit stores the bundle and activates the registration under
// .chatgpt-store.lock, refusing to replace a registration for another subject.
// A new client's registration is first written signed out and active, so a
// crash on either side of storing the tokens leaves a registration Logout
// can find, never orphaned tokens.
func (a *loginAttempt) commit(ctx context.Context, canonical string, root *os.Root) error {
	regs, err := readRegistrations(root)
	if errors.Is(err, os.ErrNotExist) {
		regs, err = registrations{Version: 1, Registrations: map[string]registration{}}, nil
	}
	if err != nil {
		return err
	}
	current, exists := regs.Registrations[a.clientID]
	if exists && current.Subject != a.verified.Subject {
		return fmt.Errorf("chatgpt: registration changed during sign-in: %w", ErrIdentityMismatch)
	}
	encoded, err := encodeTokenBundle(a.bundle)
	if err != nil {
		return err
	}
	store, _, err := credentialbackend.OpenExisting(ctx, canonical, backendConfig(a.opts.Keyring))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	reg := registration{
		ClientID:         a.clientID,
		Issuer:           Issuer,
		Subject:          a.verified.Subject,
		Email:            a.email(),
		PlanUsageEnabled: planUsageEnabled(a.bundle.scopes),
		UpdatedAt:        a.bundle.savedAt,
	}
	regs.ActiveClientID = a.clientID
	if !exists {
		pending := reg
		pending.SignedOut = true
		regs.Registrations[a.clientID] = pending
		if err := writeRegistrations(root, regs); err != nil {
			return err
		}
	}
	if err := putBundle(ctx, store, []byte(a.clientID), encoded); err != nil {
		return err
	}
	regs.Registrations[a.clientID] = reg
	return writeRegistrations(root, regs)
}

// putBundle creates or replaces key's record, including one that no longer
// authenticates (for example after the OS keyring entry was lost or reset).
func putBundle(ctx context.Context, store credentialstore.Store, key, encoded []byte) error {
	var expected *credentialstore.Version
	switch rec, err := store.Get(ctx, key); {
	case errors.Is(err, credentialstore.ErrNotFound):
	case errors.Is(err, credentialstore.ErrCorrupt):
		replacer, ok := store.(corruptReplacer)
		if !ok {
			return fmt.Errorf("chatgpt: credential store cannot replace a corrupt record: %w", err)
		}
		_, err = replacer.ReplaceCorrupt(ctx, key, encoded)
		return err
	case err != nil:
		return err
	default:
		expected = &rec.Version
	}
	_, err := store.Put(ctx, key, encoded, expected)
	return err
}

func defaultRevocationBackoff(attempt int) time.Duration {
	return time.Duration(attempt) * 500 * time.Millisecond
}

// openLogoutRecord opens the pinned store and reads key for Logout, retaining
// the open handle when the record is corrupt so Logout can purge it. Missing
// pins and deleted keyring entries return a nil store without error so Logout
// can still mark the registration signed out. The caller closes a non-nil store.
func openLogoutRecord(ctx context.Context, canonical string, key []byte, kr credentialbackend.Keyring) (credentialstore.Store, *credentialstore.Record, bool, error) {
	store, _, err := credentialbackend.OpenExisting(ctx, canonical, backendConfig(kr))
	if errors.Is(err, credentialstore.ErrNotFound) || errors.Is(err, credentialbackend.ErrKeyNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	rec, err := store.Get(ctx, key)
	switch {
	case errors.Is(err, credentialstore.ErrNotFound):
		return store, nil, false, nil
	case errors.Is(err, credentialstore.ErrCorrupt):
		return store, nil, true, nil
	case err != nil:
		_ = store.Close()
		return nil, nil, false, err
	default:
		return store, &rec, false, nil
	}
}

func deleteLogoutRecord(ctx context.Context, store credentialstore.Store, key []byte, loaded *credentialstore.Record, corrupt bool) error {
	switch {
	case loaded != nil:
		if err := store.Delete(ctx, key, loaded.Version); err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
			return fmt.Errorf("chatgpt: remove stored tokens: %w", err)
		}
	case corrupt:
		deleter, ok := store.(corruptDeleter)
		if !ok {
			return fmt.Errorf("chatgpt: credential store cannot delete a corrupt record: %w", credentialstore.ErrCorrupt)
		}
		if err := deleter.DeleteCorrupt(ctx, key); err != nil && !errors.Is(err, credentialstore.ErrNotFound) {
			return fmt.Errorf("chatgpt: remove corrupt tokens: %w", err)
		}
	}
	return nil
}

// revokeRefreshToken discovers the revocation endpoint and revokes token,
// with discovery and every attempt sharing one revocationBudget. It retries
// network errors and 5xx, never follows redirects, and reports whether the
// server answered 200.
func revokeRefreshToken(ctx context.Context, transport http.RoundTripper, clientID, token string, backoff func(int) time.Duration) bool {
	revCtx, cancel := context.WithTimeout(ctx, revocationBudget)
	defer cancel()
	meta, err := discoverOIDC(revCtx, transport)
	if err != nil || meta.RevocationEndpoint == "" {
		return false
	}
	body := url.Values{
		"token":           {token},
		"token_type_hint": {"refresh_token"},
		"client_id":       {clientID},
	}.Encode()
	// No client timeout: revCtx alone bounds discovery and all attempts.
	client := newNoRedirectClient(transport, 0)
	for attempt := 1; attempt <= revocationAttempts; attempt++ {
		if attempt > 1 {
			timer := time.NewTimer(backoff(attempt - 1))
			select {
			case <-revCtx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
		status, err := postRevocation(revCtx, client, meta.RevocationEndpoint, body)
		switch {
		case err != nil && revCtx.Err() != nil:
			return false
		case err != nil, status >= 500:
			continue
		default:
			return status == http.StatusOK
		}
	}
	return false
}

func postRevocation(ctx context.Context, client *http.Client, endpoint, body string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	// Drain a bounded body so the connection can be reused; content is unused.
	_, _ = readBoundedBody(resp.Body, maxOAuthBodyBytes)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
