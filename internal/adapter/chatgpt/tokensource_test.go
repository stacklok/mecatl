//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// tsEnv is an enrolled root with an offline OAuth fake and a synthetic clock.
type tsEnv struct {
	*siwcEnv
	clock     *testClock
	transport http.RoundTripper

	mu       sync.Mutex
	warnings []WarningKind
}

func seedBundle() TokenBundle {
	return TokenBundle{
		accessToken: "at-seed", refreshToken: "rt-seed", idToken: "id-seed", tokenType: "Bearer",
		expiresAt: testEpoch.Add(time.Hour), scopes: slices.Clone(DefaultScopes), savedAt: testEpoch,
	}
}

func seedRegistration() registration {
	return registration{
		ClientID: testClientID, Issuer: Issuer, Subject: testSubject, Email: testEmail,
		PlanUsageEnabled: true, UpdatedAt: testEpoch,
	}
}

// newTSEnv enrolls seedBundle under seedRegistration.
func newTSEnv(t *testing.T) *tsEnv {
	t.Helper()
	e := &tsEnv{siwcEnv: newSIWCEnv(t), clock: &testClock{t: testEpoch}}
	e.transport = e.fake
	b := seedBundle()
	e.seed(&b, seedRegistration())
	return e
}

// seed writes bundle (when non-nil) and makes reg the active registration.
func (e *tsEnv) seed(bundle *TokenBundle, reg registration) {
	e.t.Helper()
	ctx := context.Background()
	if err := withStoreLock(ctx, e.root, true, func(string, *os.Root) error { return nil }); err != nil {
		e.t.Fatal(err)
	}
	if bundle != nil {
		e.putBundle(*bundle)
	}
	if err := withStoreLock(ctx, e.root, false, func(_ string, root *os.Root) error {
		return writeRegistrations(root, registrations{
			Version: 1, ActiveClientID: reg.ClientID, Registrations: map[string]registration{reg.ClientID: reg},
		})
	}); err != nil {
		e.t.Fatal(err)
	}
}

// putBundle replaces the stored record without taking .chatgpt-store.lock,
// as an out-of-band writer would.
func (e *tsEnv) putBundle(b TokenBundle) {
	e.t.Helper()
	ctx := context.Background()
	store, _, err := credentialbackend.ResolveAndOpen(ctx, e.root, credentialbackend.ModeKeyring, backendConfig(e.kr))
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	key := []byte(testClientID)
	var expected *credentialstore.Version
	if rec, err := store.Get(ctx, key); err == nil {
		expected = &rec.Version
	}
	data, err := encodeTokenBundle(b)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := store.Put(ctx, key, data, expected); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tsEnv) source() *TokenSource {
	e.t.Helper()
	s, err := NewTokenSource(TokenSourceOptions{
		Root: e.root, Transport: e.transport, Keyring: e.kr, Now: e.clock.now,
		OnWarning: func(k WarningKind) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.warnings = append(e.warnings, k)
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (e *tsEnv) gotWarnings() []WarningKind {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.warnings)
}

func (e *tsEnv) tokenCalls() int { return e.fake.count(TokenEndpoint) }

func (e *tsEnv) reg() registration {
	e.t.Helper()
	return e.registrations().Registrations[testClientID]
}

// expire moves the clock past the default refresh threshold of seedBundle.
func (e *tsEnv) expire() { e.clock.advance(56 * time.Minute) }

// respond makes every token request answer status with body fields.
func (e *tsEnv) respond(status int, fields map[string]any) {
	e.fake.set(func(f *oauthFake) {
		f.tokenFn = func(url.Values) (int, []byte, http.Header) { return status, mustJSON(e.t, fields), nil }
	})
}

func refreshed(kv ...any) map[string]any {
	return with(map[string]any{
		"access_token": "at-new", "refresh_token": "rt-new", "token_type": "bearer", "expires_in": 3600,
	}, kv...)
}

func (e *tsEnv) idToken(kv ...any) string {
	claims := with(baseClaims(e.clock.now()), append([]any{"nonce", nil}, kv...)...)
	return sign(e.t, jwt.SigningMethodRS256, e.fake.keys.rsa, "k1", claims, nil)
}

func (e *tsEnv) assertSignedOutAndDeleted() {
	e.t.Helper()
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) {
		e.t.Fatalf("record retained: %v", err)
	}
	if reg := e.reg(); !reg.SignedOut || !reg.UpdatedAt.Equal(e.clock.now()) {
		e.t.Fatalf("registration = %+v", reg)
	}
}

func (e *tsEnv) assertUnchanged() {
	e.t.Helper()
	if b := e.bundle(testClientID); b.accessToken != "at-seed" || b.refreshToken != "rt-seed" {
		e.t.Fatalf("stored bundle changed: access %q", b.accessToken)
	}
	if reg := e.reg(); reg != seedRegistration() {
		e.t.Fatalf("registration changed: %+v", reg)
	}
}

func TestNewTokenSourceValidatesRoot(t *testing.T) {
	for _, root := range []string{"", "relative/root", "/tmp/../tmp/x/"} {
		if _, err := NewTokenSource(TokenSourceOptions{Root: root}); !errors.Is(err, ErrStateInvalid) {
			t.Errorf("root %q: err = %v", root, err)
		}
	}
}

func TestTokenSourceEnrollmentStates(t *testing.T) {
	ctx := context.Background()
	t.Run("no root", func(t *testing.T) {
		s, err := NewTokenSource(TokenSourceOptions{Root: newRoot(t), Keyring: &spyKeyring{fail: true}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.AccessToken(ctx); !errors.Is(err, ErrNotEnrolled) {
			t.Fatalf("AccessToken err = %v", err)
		}
		if _, err := s.RefreshRejected(ctx, "x"); !errors.Is(err, ErrNotEnrolled) {
			t.Fatalf("RefreshRejected err = %v", err)
		}
	})
	t.Run("no registrations", func(t *testing.T) {
		root := newRoot(t)
		openRoot(t, root)
		s, _ := NewTokenSource(TokenSourceOptions{Root: root, Keyring: &spyKeyring{fail: true}})
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.AccessToken(ctx); !errors.Is(err, ErrNotEnrolled) {
			t.Fatalf("err = %v", err)
		}
	})
	for name, tc := range map[string]struct {
		mutate func(*registration)
		want   error
	}{
		"signed out": {func(r *registration) { r.SignedOut = true }, ErrSignedOut},
		"plan usage": {func(r *registration) { r.PlanUsageEnabled = false }, ErrPlanUsageNotEnabled},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTSEnv(t)
			reg := seedRegistration()
			tc.mutate(&reg)
			e.seed(nil, reg)
			e.expire()
			s := e.source()
			if _, err := s.AccessToken(ctx); !errors.Is(err, tc.want) {
				t.Fatalf("AccessToken err = %v", err)
			}
			if _, err := s.RefreshRejected(ctx, "at-seed"); !errors.Is(err, tc.want) {
				t.Fatalf("RefreshRejected err = %v", err)
			}
			if e.tokenCalls() != 0 {
				t.Fatal("token endpoint called")
			}
		})
	}
	t.Run("no active registration", func(t *testing.T) {
		e := newTSEnv(t)
		if err := withStoreLock(ctx, e.root, false, func(_ string, root *os.Root) error {
			regs, _ := readRegistrations(root)
			regs.ActiveClientID = ""
			return writeRegistrations(root, regs)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.source().AccessToken(ctx); !errors.Is(err, ErrNotEnrolled) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestTokenSourceCrashWindowRepair(t *testing.T) {
	ctx := context.Background()
	for name, pinned := range map[string]bool{"no record": true, "no backend pin": false} {
		t.Run(name, func(t *testing.T) {
			e := &tsEnv{siwcEnv: newSIWCEnv(t), clock: &testClock{t: testEpoch}}
			e.transport = e.fake
			if pinned {
				b := seedBundle()
				e.seed(&b, seedRegistration())
				store, _, err := credentialbackend.OpenExisting(ctx, e.root, backendConfig(e.kr))
				if err != nil {
					t.Fatal(err)
				}
				rec, _ := store.Get(ctx, []byte(testClientID))
				if err := store.Delete(ctx, []byte(testClientID), rec.Version); err != nil {
					t.Fatal(err)
				}
				_ = store.Close()
			} else {
				e.seed(nil, seedRegistration())
			}
			e.clock.advance(time.Minute)
			if _, err := e.source().AccessToken(ctx); !errors.Is(err, ErrSignedOut) {
				t.Fatalf("err = %v", err)
			}
			reg := e.reg()
			if !reg.SignedOut || !reg.UpdatedAt.Equal(e.clock.now()) {
				t.Fatalf("registration not repaired: %+v", reg)
			}
			if st, _ := InspectStatus(e.root); st.State != StateSignedOut {
				t.Fatalf("status = %+v", st)
			}
			if e.tokenCalls() != 0 {
				t.Fatal("token endpoint called")
			}
		})
	}
}

func TestTokenSourceRefreshThreshold(t *testing.T) {
	ctx := context.Background()
	expires := testEpoch.Add(time.Hour)
	for name, tc := range map[string]struct {
		earliest  time.Time
		threshold time.Time
	}{
		"default skew":         {time.Time{}, expires.Add(-5 * time.Minute)},
		"earliest clamps":      {expires.Add(-2 * time.Minute), expires.Add(-2 * time.Minute)},
		"earliest too early":   {expires.Add(-30 * time.Minute), expires.Add(-5 * time.Minute)},
		"earliest past expiry": {expires.Add(time.Minute), expires.Add(-5 * time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTSEnv(t)
			b := seedBundle()
			b.earliestRefreshAt = tc.earliest
			e.putBundle(b)
			e.respond(http.StatusOK, refreshed())
			s := e.source()
			e.clock.t = tc.threshold.Add(-time.Second)
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" || e.tokenCalls() != 0 {
				t.Fatalf("before threshold: %q %v calls=%d", tok, err, e.tokenCalls())
			}
			e.clock.t = tc.threshold
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-new" || e.tokenCalls() != 1 {
				t.Fatalf("at threshold: %q %v calls=%d", tok, err, e.tokenCalls())
			}
			form := e.fake.tokenForms[0]
			want := url.Values{
				"grant_type": {"refresh_token"}, "refresh_token": {"rt-seed"},
				"client_id": {testClientID}, "resource": {APIBaseURL},
			}
			if form.Encode() != want.Encode() {
				t.Fatalf("refresh form = %v", form)
			}
			got := e.bundle(testClientID)
			if got.accessToken != "at-new" || got.refreshToken != "rt-new" || got.idToken != "id-seed" ||
				!got.expiresAt.Equal(tc.threshold.Add(time.Hour)) || !got.savedAt.Equal(tc.threshold) ||
				!slices.Equal(got.scopes, DefaultScopes) {
				t.Fatalf("stored bundle = %+v", got)
			}
			// The rotated token is fresh: no further refresh.
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-new" || e.tokenCalls() != 1 {
				t.Fatalf("after refresh: %q %v", tok, err)
			}
		})
	}
}

func TestTokenSourceKeepsRefreshTokenWhenOmitted(t *testing.T) {
	e := newTSEnv(t)
	e.respond(http.StatusOK, refreshed("refresh_token", nil, "earliest_refresh_at", testEpoch.Add(90*time.Minute).Format(time.RFC3339)))
	e.expire()
	if tok, err := e.source().AccessToken(context.Background()); err != nil || tok != "at-new" {
		t.Fatalf("AccessToken = %q %v", tok, err)
	}
	if b := e.bundle(testClientID); b.refreshToken != "rt-seed" || !b.earliestRefreshAt.Equal(testEpoch.Add(90*time.Minute)) {
		t.Fatalf("stored bundle = %+v", b)
	}
}

func TestTokenSourceObservesLogoutAndReloginAcrossHandles(t *testing.T) {
	ctx := context.Background()
	e := &tsEnv{siwcEnv: newSIWCEnv(t), clock: &testClock{t: testEpoch}}
	e.transport = e.fake
	e.login()
	a, b := e.source(), e.source()
	first, err := a.AccessToken(ctx)
	if err != nil || first != "at-SECRET-1" {
		t.Fatalf("a = %q %v", first, err)
	}
	if _, err := Logout(ctx, e.logoutOptions()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*TokenSource{a, b} {
		if _, err := s.AccessToken(ctx); !errors.Is(err, ErrSignedOut) {
			t.Fatalf("after logout err = %v", err)
		}
	}
	e.login()
	for _, s := range []*TokenSource{a, b} {
		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-SECRET-2" {
			t.Fatalf("after re-login = %q %v", tok, err)
		}
	}
}

// The cached store handle spares the keyring on the fast path without caching
// tokens: rotation, logout, and re-login by other handles show immediately.
func TestTokenSourceCachesStoreHandleNotTokens(t *testing.T) {
	ctx := context.Background()
	e := newTSEnv(t)
	s := e.source()
	accessN := func(want string) {
		t.Helper()
		before := e.kr.getCount()
		for range 5 {
			if tok, err := s.AccessToken(ctx); err != nil || tok != want {
				t.Fatalf("AccessToken = %q %v; want %q", tok, err, want)
			}
		}
		if n := e.kr.getCount() - before; n > 1 {
			t.Fatalf("keyring Get calls = %d; want at most 1", n)
		}
	}
	accessN("at-seed")

	rotated := seedBundle()
	rotated.accessToken = "at-rotated"
	e.putBundle(rotated)
	before := e.kr.getCount()
	if tok, err := s.AccessToken(ctx); err != nil || tok != "at-rotated" {
		t.Fatalf("after rotation = %q %v", tok, err)
	}
	if n := e.kr.getCount() - before; n != 0 {
		t.Fatalf("rotation reopened the store: %d keyring Get calls", n)
	}

	if _, err := Logout(ctx, e.logoutOptions()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AccessToken(ctx); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("after logout err = %v", err)
	}
	e.login()
	accessN("at-SECRET-1")
	if e.tokenCalls() != 1 {
		t.Fatalf("token endpoint calls = %d", e.tokenCalls())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
}

// conflictThenMissing models a record that conflicts on Put and is gone by
// the follow-up Get.
type conflictThenMissing struct{ credentialstore.Store }

func (conflictThenMissing) Put(context.Context, []byte, []byte, *credentialstore.Version) (credentialstore.Record, error) {
	return credentialstore.Record{}, credentialstore.ErrConflict
}

func (conflictThenMissing) Get(context.Context, []byte) (credentialstore.Record, error) {
	return credentialstore.Record{}, credentialstore.ErrNotFound
}

func TestPutOrAdoptDeletedRecordSignsOut(t *testing.T) {
	e := newTSEnv(t)
	st := &refreshState{store: conflictThenMissing{}, key: []byte(testClientID)}
	_, adopted, err := e.source().putOrAdopt(context.Background(), st, seedBundle(), credentialstore.Version{})
	if !errors.Is(err, ErrSignedOut) || adopted != "" {
		t.Fatalf("putOrAdopt = %q %v", adopted, err)
	}
	if w := e.gotWarnings(); len(w) != 0 {
		t.Fatalf("warnings = %v", w)
	}
}

// A sign-in that lands between the rotated Put and the verified id_token Put
// wins: its bundle is adopted and the spent refresh token is never replayed.
func TestTokenSourceRefreshedIDTokenConflictAdopts(t *testing.T) {
	e := newTSEnv(t)
	e.expire()
	e.respond(http.StatusOK, refreshed("id_token", e.idToken("email", "new@example.com")))
	newer := seedBundle()
	newer.accessToken, newer.refreshToken, newer.expiresAt = "at-other", "rt-other", e.clock.now().Add(time.Hour)
	var once sync.Once
	e.transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == testJWKSURI {
			once.Do(func() { e.putBundle(newer) })
		}
		return e.fake.RoundTrip(r)
	})
	if tok, err := e.source().AccessToken(context.Background()); err != nil || tok != "at-other" {
		t.Fatalf("AccessToken = %q %v", tok, err)
	}
	if b := e.bundle(testClientID); b.accessToken != "at-other" || b.refreshToken != "rt-other" {
		t.Fatalf("stored bundle = %+v", b)
	}
	if reg := e.reg(); reg != seedRegistration() {
		t.Fatalf("registration changed: %+v", reg)
	}
	if w := e.gotWarnings(); !slices.Equal(w, []WarningKind{WarningRefreshConflictAdopted}) {
		t.Fatalf("warnings = %v", w)
	}
	if e.tokenCalls() != 1 {
		t.Fatalf("token calls = %d", e.tokenCalls())
	}
}

// gateTokenEndpoint blocks token requests until release closes, reporting
// each arrival on started.
func gateTokenEndpoint(next http.RoundTripper, started chan<- context.Context, release <-chan struct{}) http.RoundTripper {
	return rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == TokenEndpoint {
			started <- r.Context()
			<-release
		}
		return next.RoundTrip(r)
	})
}

func TestTokenSourceRefreshSurvivesCallerCancellation(t *testing.T) {
	e := newTSEnv(t)
	started, release := make(chan context.Context, 1), make(chan struct{})
	e.transport = gateTokenEndpoint(e.fake, started, release)
	e.respond(http.StatusOK, refreshed())
	e.expire()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.source().AccessToken(ctx)
		done <- err
	}()
	reqCtx := <-started
	cancel()
	// Derived contexts cancel synchronously, so the in-flight request would
	// already observe the caller's cancellation.
	if err := reqCtx.Err(); err != nil {
		t.Fatalf("token request context ended with the caller: %v", err)
	}
	close(release)
	<-done
	if b := e.bundle(testClientID); b.accessToken != "at-new" || b.refreshToken != "rt-new" {
		t.Fatalf("rotated tokens lost: %+v", b)
	}
	if dl, ok := reqCtx.Deadline(); !ok || dl.After(time.Now().Add(tokenTimeout)) {
		t.Fatalf("token request deadline = %v %v", dl, ok)
	}
}

// awaitSingleRefresh waits for the first gated token request and for every
// caller to have started, then confirms no second token request begins within
// a bounded window while the first is held, and releases the gate.
func awaitSingleRefresh(t *testing.T, started <-chan context.Context, entered *sync.WaitGroup, release chan<- struct{}) {
	t.Helper()
	<-started
	entered.Wait()
	select {
	case <-started:
		t.Error("second token request started while the first was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
}

func TestTokenSourceConcurrentProactiveRefresh(t *testing.T) {
	e := newTSEnv(t)
	e.respond(http.StatusOK, refreshed())
	e.expire()
	started, release := make(chan context.Context, 3), make(chan struct{})
	e.transport = gateTokenEndpoint(e.fake, started, release)
	sources := []*TokenSource{e.source(), e.source(), e.source()}
	tokens := make([]string, len(sources))
	var wg, entered sync.WaitGroup
	entered.Add(len(sources))
	for i, s := range sources {
		wg.Go(func() {
			entered.Done()
			tok, err := s.AccessToken(context.Background())
			if err != nil {
				t.Error(err)
			}
			tokens[i] = tok
		})
	}
	awaitSingleRefresh(t, started, &entered, release)
	wg.Wait()
	if e.tokenCalls() != 1 {
		t.Fatalf("token endpoint calls = %d", e.tokenCalls())
	}
	for _, tok := range tokens {
		if tok != "at-new" {
			t.Fatalf("tokens = %q", tokens)
		}
	}
}

func TestTokenSourceRefreshRejected(t *testing.T) {
	ctx := context.Background()
	e := newTSEnv(t)
	e.respond(http.StatusOK, refreshed())
	s := e.source()
	// A sibling already replaced the rejected token with a fresh one.
	if tok, err := s.RefreshRejected(ctx, "at-old"); err != nil || tok != "at-seed" || e.tokenCalls() != 0 {
		t.Fatalf("adopt = %q %v calls=%d", tok, err, e.tokenCalls())
	}
	// The current token itself was rejected: refresh even though unexpired.
	if tok, err := s.RefreshRejected(ctx, "at-seed"); err != nil || tok != "at-new" || e.tokenCalls() != 1 {
		t.Fatalf("refresh = %q %v calls=%d", tok, err, e.tokenCalls())
	}
}

func TestTokenSourceConflictAdoptsNewerBundle(t *testing.T) {
	e := newTSEnv(t)
	e.respond(http.StatusOK, refreshed())
	e.expire()
	s := e.source()
	newer := seedBundle()
	newer.accessToken, newer.refreshToken, newer.expiresAt = "at-other", "rt-other", e.clock.now().Add(time.Hour)
	s.afterTokenResponse = func(context.Context) { e.putBundle(newer) }
	tok, err := s.AccessToken(context.Background())
	if err != nil || tok != "at-other" {
		t.Fatalf("AccessToken = %q %v", tok, err)
	}
	if b := e.bundle(testClientID); b.accessToken != "at-other" || b.refreshToken != "rt-other" {
		t.Fatalf("stored bundle = %+v", b)
	}
	if w := e.gotWarnings(); !slices.Equal(w, []WarningKind{WarningRefreshConflictAdopted}) {
		t.Fatalf("warnings = %v", w)
	}
	if e.tokenCalls() != 1 {
		t.Fatalf("spent refresh token replayed: calls = %d", e.tokenCalls())
	}
}

func TestTokenSourceRefreshedIDToken(t *testing.T) {
	ctx := context.Background()
	jwksDown := func(next http.RoundTripper) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == testJWKSURI {
				return nil, errors.New("network down")
			}
			return next.RoundTrip(r)
		})
	}

	t.Run("valid", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		idt := e.idToken("email", "new@example.com")
		e.respond(http.StatusOK, refreshed("id_token", idt))
		if tok, err := e.source().AccessToken(ctx); err != nil || tok != "at-new" {
			t.Fatalf("AccessToken = %q %v", tok, err)
		}
		if b := e.bundle(testClientID); b.idToken != idt || b.refreshToken != "rt-new" {
			t.Fatal("refreshed id_token not stored")
		}
		if reg := e.reg(); reg.Email != "new@example.com" || reg.SignedOut || !reg.PlanUsageEnabled {
			t.Fatalf("registration = %+v", reg)
		}
		if w := e.gotWarnings(); len(w) != 0 {
			t.Fatalf("warnings = %v", w)
		}
	})

	for name, setup := range map[string]func(e *tsEnv) string{
		"jwks fetch error": func(e *tsEnv) string {
			e.transport = jwksDown(e.fake)
			return e.idToken()
		},
		"unknown kid": func(e *tsEnv) string {
			claims := with(baseClaims(e.clock.now()), "nonce", nil)
			return sign(e.t, jwt.SigningMethodRS256, e.fake.keys.rsa, "k-rotated", claims, nil)
		},
	} {
		t.Run("transient "+name, func(t *testing.T) {
			e := newTSEnv(t)
			e.expire()
			e.respond(http.StatusOK, refreshed("id_token", setup(e)))
			if tok, err := e.source().AccessToken(ctx); err != nil || tok != "at-new" {
				t.Fatalf("AccessToken = %q %v", tok, err)
			}
			if b := e.bundle(testClientID); b.idToken != "id-seed" || b.accessToken != "at-new" || b.refreshToken != "rt-new" {
				t.Fatalf("stored bundle = %+v", b)
			}
			if w := e.gotWarnings(); !slices.Equal(w, []WarningKind{WarningRefreshIDTokenSkipped}) {
				t.Fatalf("warnings = %v", w)
			}
			if reg := e.reg(); reg.SignedOut {
				t.Fatal("signed out on transient id_token failure")
			}
		})
	}

	for name, tc := range map[string]struct {
		token    func(e *tsEnv) string
		scope    string
		mismatch bool
	}{
		"sub mismatch": {token: func(e *tsEnv) string { return e.idToken("sub", "someone-else") }, mismatch: true},
		"bad signature": {token: func(e *tsEnv) string {
			return sign(e.t, jwt.SigningMethodRS256, e.fake.keys.rsaWeak, "k1", with(baseClaims(e.clock.now()), "nonce", nil), nil)
		}},
		"disallowed alg": {token: func(e *tsEnv) string {
			return sign(e.t, jwt.SigningMethodHS256, []byte("0123456789abcdef0123456789abcdef"), "k1", with(baseClaims(e.clock.now()), "nonce", nil), nil)
		}},
		"wrong audience": {token: func(e *tsEnv) string { return e.idToken("aud", "other-client") }},
		// The id_token check runs before the scope check.
		"sub mismatch and scope lost": {
			token: func(e *tsEnv) string { return e.idToken("sub", "someone-else") }, scope: "openid email", mismatch: true,
		},
	} {
		t.Run("terminal "+name, func(t *testing.T) {
			e := newTSEnv(t)
			e.expire()
			fields := refreshed("id_token", tc.token(e))
			if tc.scope != "" {
				fields["scope"] = tc.scope
			}
			e.respond(http.StatusOK, fields)
			_, err := e.source().AccessToken(ctx)
			if !errors.Is(err, ErrSignedOut) || errors.Is(err, ErrIdentityMismatch) != tc.mismatch {
				t.Fatalf("err = %v", err)
			}
			e.assertSignedOutAndDeleted()
			if !e.reg().PlanUsageEnabled {
				t.Fatal("scope check ran before the id_token check")
			}
		})
	}
}

func TestTokenSourceRefreshedScope(t *testing.T) {
	ctx := context.Background()
	t.Run("lost plan scope", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		e.respond(http.StatusOK, refreshed("scope", "openid email offline_access"))
		if _, err := e.source().AccessToken(ctx); !errors.Is(err, ErrPlanUsageNotEnabled) {
			t.Fatalf("err = %v", err)
		}
		reg := e.reg()
		if reg.PlanUsageEnabled || reg.SignedOut || !reg.UpdatedAt.Equal(e.clock.now()) {
			t.Fatalf("registration = %+v", reg)
		}
		if b := e.bundle(testClientID); b.refreshToken != "rt-new" || !slices.Equal(b.scopes, []string{"openid", "email", "offline_access"}) {
			t.Fatalf("stored bundle = %+v", b)
		}
		if _, err := e.source().AccessToken(ctx); !errors.Is(err, ErrPlanUsageNotEnabled) {
			t.Fatalf("next call err = %v", err)
		}
	})
	t.Run("omitted scope preserved", func(t *testing.T) {
		e := newTSEnv(t)
		b := seedBundle()
		b.scopes = []string{"openid", RequiredPlanUsageScope}
		e.putBundle(b)
		e.expire()
		e.respond(http.StatusOK, refreshed("scope", " "))
		if tok, err := e.source().AccessToken(ctx); err != nil || tok != "at-new" {
			t.Fatalf("AccessToken = %q %v", tok, err)
		}
		if got := e.bundle(testClientID); !slices.Equal(got.scopes, []string{"openid", RequiredPlanUsageScope}) {
			t.Fatalf("scopes = %q", got.scopes)
		}
	})
}

func TestTokenSourceTransientRefreshFailures(t *testing.T) {
	ctx := context.Background()
	failures := map[string]func(e *tsEnv){
		"network": func(e *tsEnv) {
			e.transport = rtFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") })
		},
		"429": func(e *tsEnv) { e.respond(http.StatusTooManyRequests, map[string]any{}) },
		"500": func(e *tsEnv) { e.respond(http.StatusInternalServerError, map[string]any{}) },
		"temporarily_unavailable": func(e *tsEnv) {
			e.respond(http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"})
		},
		"malformed": func(e *tsEnv) { e.respond(http.StatusOK, refreshed("token_type", "mac", "refresh_token", nil)) },
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			t.Run("proactive before expiry", func(t *testing.T) {
				e := newTSEnv(t)
				fail(e)
				e.expire()
				if tok, err := e.source().AccessToken(ctx); err != nil || tok != "at-seed" {
					t.Fatalf("AccessToken = %q %v", tok, err)
				}
				e.assertUnchanged()
			})
			t.Run("after expiry", func(t *testing.T) {
				e := newTSEnv(t)
				fail(e)
				e.clock.advance(2 * time.Hour)
				_, err := e.source().AccessToken(ctx)
				if !errors.Is(err, ErrTransientRefresh) || errors.Is(err, ErrSignedOut) {
					t.Fatalf("err = %v", err)
				}
				e.assertUnchanged()
			})
			t.Run("reactive", func(t *testing.T) {
				e := newTSEnv(t)
				fail(e)
				if _, err := e.source().RefreshRejected(ctx, "at-seed"); !errors.Is(err, ErrTransientRefresh) {
					t.Fatalf("err = %v", err)
				}
				e.assertUnchanged()
			})
		})
	}
}

func TestTokenSourceTerminalRefreshErrors(t *testing.T) {
	shapes := map[string]func(string) map[string]any{
		"string": func(code string) map[string]any { return map[string]any{"error": code} },
		"nested": func(code string) map[string]any {
			return map[string]any{"error": map[string]any{"code": code, "message": "SECRET"}}
		},
		"top-level": func(code string) map[string]any { return map[string]any{"code": code} },
	}
	for _, code := range []string{
		"invalid_grant", "invalid_refresh_token", "token_expired",
		"refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused",
	} {
		for shape, body := range shapes {
			t.Run(code+"/"+shape, func(t *testing.T) {
				e := newTSEnv(t)
				e.expire()
				e.respond(http.StatusBadRequest, body(code))
				if _, err := e.source().AccessToken(context.Background()); !errors.Is(err, ErrSignedOut) {
					t.Fatalf("err = %v", err)
				}
				e.assertSignedOutAndDeleted()
			})
		}
	}
}

func TestTokenSourceInvalidClient(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"string":    {"error": "invalid_client"},
		"nested":    {"error": map[string]any{"code": "invalid_client"}},
		"top-level": {"code": "invalid_client"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTSEnv(t)
			e.expire()
			e.respond(http.StatusUnauthorized, body)
			_, err := e.source().AccessToken(context.Background())
			if !errors.Is(err, ErrInvalidClient) || errors.Is(err, ErrSignedOut) || errors.Is(err, ErrTransientRefresh) {
				t.Fatalf("err = %v", err)
			}
			e.assertUnchanged()
			if e.tokenCalls() != 1 {
				t.Fatalf("token calls = %d", e.tokenCalls())
			}
		})
	}
}

func TestTokenSourceProactiveRefreshBackoff(t *testing.T) {
	ctx := context.Background()

	t.Run("skips retries until cooldown expires, reactive and expiry bypass", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		e.respond(http.StatusInternalServerError, map[string]any{})
		s := e.source()

		// First proactive failure falls back to the unexpired token and arms backoff.
		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" {
			t.Fatalf("first AccessToken = %q %v", tok, err)
		}
		if e.tokenCalls() != 1 {
			t.Fatalf("token calls = %d, want 1", e.tokenCalls())
		}
		// Subsequent calls inside proactiveRefreshBackoff do not hit the network.
		e.clock.advance(proactiveRefreshBackoff - time.Second)
		for range 3 {
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" {
				t.Fatalf("during backoff AccessToken = %q %v", tok, err)
			}
		}
		if e.tokenCalls() != 1 {
			t.Fatalf("token calls during backoff = %d, want 1", e.tokenCalls())
		}

		// Reactive 401 refresh bypasses proactive backoff immediately and clears it on success.
		e.respond(http.StatusOK, refreshed())
		if tok, err := s.RefreshRejected(ctx, "at-seed"); err != nil || tok != "at-new" {
			t.Fatalf("RefreshRejected = %q %v", tok, err)
		}
		if e.tokenCalls() != 2 {
			t.Fatalf("token calls after reactive = %d, want 2", e.tokenCalls())
		}
	})

	t.Run("retries after cooldown elapses", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		e.respond(http.StatusInternalServerError, map[string]any{})
		s := e.source()

		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" {
			t.Fatalf("first AccessToken = %q %v", tok, err)
		}
		e.clock.advance(proactiveRefreshBackoff)
		e.respond(http.StatusOK, refreshed())
		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-new" {
			t.Fatalf("after cooldown AccessToken = %q %v", tok, err)
		}
		if e.tokenCalls() != 2 {
			t.Fatalf("token calls = %d, want 2", e.tokenCalls())
		}
	})

	t.Run("expired token bypasses proactive backoff", func(t *testing.T) {
		e := newTSEnv(t)
		// 10s before expiry, inside refreshSkew and shorter than proactiveRefreshBackoff.
		e.clock.advance(time.Hour - 10*time.Second)
		e.respond(http.StatusInternalServerError, map[string]any{})
		s := e.source()

		if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" {
			t.Fatalf("before expiry AccessToken = %q %v", tok, err)
		}
		e.clock.advance(10 * time.Second)
		if _, err := s.AccessToken(ctx); !errors.Is(err, ErrTransientRefresh) {
			t.Fatalf("after expiry err = %v, want ErrTransientRefresh", err)
		}
		if e.tokenCalls() != 2 {
			t.Fatalf("token calls = %d, want 2", e.tokenCalls())
		}
	})

	t.Run("concurrent waiters observe backoff under lock", func(t *testing.T) {
		e := newTSEnv(t)
		started, release := make(chan context.Context, 1), make(chan struct{})
		e.transport = gateTokenEndpoint(e.fake, started, release)
		e.respond(http.StatusInternalServerError, map[string]any{})
		e.expire()
		s := e.source()

		type res struct {
			tok string
			err error
		}
		ch := make(chan res, 2)
		go func() {
			tok, err := s.AccessToken(ctx)
			ch <- res{tok, err}
		}()
		<-started
		go func() {
			tok, err := s.AccessToken(ctx)
			ch <- res{tok, err}
		}()
		time.Sleep(20 * time.Millisecond)
		close(release)
		for range 2 {
			r := <-ch
			if r.err != nil || r.tok != "at-seed" {
				t.Fatalf("concurrent AccessToken = %q %v", r.tok, r.err)
			}
		}
		if e.tokenCalls() != 1 {
			t.Fatalf("concurrent token calls = %d, want 1", e.tokenCalls())
		}
	})
}

func TestTokenSourceRefreshOmittedExpiresInAndRotatedTokenPersistence(t *testing.T) {
	ctx := context.Background()

	t.Run("omitted expires_in uses bounded fallback lifetime", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		now := e.clock.now()
		e.respond(http.StatusOK, refreshed("expires_in", nil))
		tok, err := e.source().AccessToken(ctx)
		if err != nil || tok != "at-new" {
			t.Fatalf("AccessToken = %q %v", tok, err)
		}
		got := e.bundle(testClientID)
		if got.refreshToken != "rt-new" || !got.expiresAt.Equal(now.Add(defaultRefreshLifetime)) {
			t.Fatalf("bundle = refresh:%q expiresAt:%v, want rt-new / %v", got.refreshToken, got.expiresAt, now.Add(defaultRefreshLifetime))
		}
	})

	for name, bad := range map[string]map[string]any{
		"zero expires_in":     refreshed("expires_in", 0),
		"negative expires_in": refreshed("expires_in", -10),
		"bad token_type":      refreshed("token_type", "mac"),
		"empty access_token":  refreshed("access_token", ""),
	} {
		t.Run("persists rotated refresh_token on "+name, func(t *testing.T) {
			e := newTSEnv(t)
			e.expire()
			e.respond(http.StatusOK, bad)
			s := e.source()

			// Proactive failure falls back to old access token but persists rt-new.
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-seed" {
				t.Fatalf("proactive AccessToken = %q %v", tok, err)
			}
			got := e.bundle(testClientID)
			if got.accessToken != "at-seed" || got.refreshToken != "rt-new" || !got.expiresAt.Equal(seedBundle().expiresAt) {
				t.Fatalf("stored bundle = access:%q refresh:%q expires:%v", got.accessToken, got.refreshToken, got.expiresAt)
			}

			// Next refresh uses rt-new, never replaying the spent rt-seed.
			var seenRT string
			e.fake.set(func(f *oauthFake) {
				f.tokenFn = func(form url.Values) (int, []byte, http.Header) {
					seenRT = form.Get("refresh_token")
					return http.StatusOK, mustJSON(t, refreshed("access_token", "at-final", "refresh_token", "rt-final")), nil
				}
			})
			e.clock.advance(proactiveRefreshBackoff)
			if tok, err := s.AccessToken(ctx); err != nil || tok != "at-final" {
				t.Fatalf("follow-up AccessToken = %q %v", tok, err)
			}
			if seenRT != "rt-new" {
				t.Fatalf("follow-up posted refresh_token = %q, want rt-new", seenRT)
			}
		})
	}
}

func TestTokenSourceLogoutSerializesWithRefresh(t *testing.T) {
	ctx := context.Background()
	e := newTSEnv(t)
	started, release := make(chan context.Context, 1), make(chan struct{})
	e.transport = gateTokenEndpoint(e.fake, started, release)
	e.respond(http.StatusOK, refreshed())
	e.expire()
	refreshDone := make(chan error, 1)
	go func() {
		_, err := e.source().AccessToken(ctx)
		refreshDone <- err
	}()
	<-started
	logoutDone := make(chan error, 1)
	go func() {
		_, err := Logout(ctx, e.logoutOptions())
		logoutDone <- err
	}()
	select {
	case err := <-logoutDone:
		t.Fatalf("Logout ran during a refresh: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-refreshDone; err != nil {
		t.Fatal(err)
	}
	if err := <-logoutDone; err != nil {
		t.Fatal(err)
	}
	// Logout saw and revoked the rotated refresh token.
	if n := len(e.fake.revokeForms); n != 1 || e.fake.revokeForms[0].Get("token") != "rt-new" {
		t.Fatalf("revocations = %v", e.fake.revokeForms)
	}
	if _, err := e.record(testClientID); !errors.Is(err, credentialstore.ErrNotFound) || !e.reg().SignedOut {
		t.Fatalf("not signed out: %v", err)
	}
	if _, err := e.source().AccessToken(ctx); !errors.Is(err, ErrSignedOut) {
		t.Fatalf("err = %v", err)
	}
}

// A terminal outcome whose CAS Delete loses to a newer out-of-band sign-in
// must leave that sign-in intact.
func TestTokenSourceStaleTerminalKeepsNewerSignIn(t *testing.T) {
	relogin := func(e *tsEnv) TokenBundle {
		b := seedBundle()
		b.accessToken, b.refreshToken, b.expiresAt = "at-relogin", "rt-relogin", e.clock.now().Add(time.Hour)
		return b
	}
	check := func(t *testing.T, e *tsEnv, s *TokenSource) {
		t.Helper()
		if _, err := s.AccessToken(context.Background()); !errors.Is(err, ErrSignedOut) {
			t.Fatalf("err = %v", err)
		}
		if b := e.bundle(testClientID); b.accessToken != "at-relogin" {
			t.Fatalf("newer sign-in deleted: %+v", b)
		}
		if reg := e.reg(); reg.SignedOut {
			t.Fatalf("newer sign-in marked signed out: %+v", reg)
		}
	}
	t.Run("refresh error", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		e.respond(http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		s := e.source()
		s.afterTokenResponse = func(context.Context) { e.putBundle(relogin(e)) }
		check(t, e, s)
	})
	t.Run("refreshed id_token", func(t *testing.T) {
		e := newTSEnv(t)
		e.expire()
		e.respond(http.StatusOK, refreshed("id_token", e.idToken("sub", "someone-else")))
		// The sign-in lands after the rotated Put, during the JWKS fetch the
		// id_token check triggers.
		var once sync.Once
		e.transport = rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == testJWKSURI {
				once.Do(func() { e.putBundle(relogin(e)) })
			}
			return e.fake.RoundTrip(r)
		})
		check(t, e, e.source())
	})
}
