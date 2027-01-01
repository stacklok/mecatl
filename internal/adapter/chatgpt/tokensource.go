//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package chatgpt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
)

// TokenSourceOptions configures NewTokenSource.
type TokenSourceOptions struct {
	// Root is the absolute, clean store root.
	Root string
	// Transport carries OpenAI requests; nil uses http.DefaultTransport.
	Transport http.RoundTripper
	// Keyring overrides the OS keyring; nil uses it.
	Keyring credentialbackend.Keyring
	// Now overrides the clock; nil uses time.Now.
	Now func() time.Time
	// OnWarning, when set, receives non-fatal refresh conditions.
	OnWarning func(WarningKind)
}

// TokenSource is a BearerSource over the stored SIWC tokens. It keeps no
// token in memory: every call reads registrations.json and the credential
// store, so logout and re-login by another handle or process take effect on
// the next call. Refreshes are serialized by .chatgpt-store.lock. The opened
// store handle (not its contents) is cached so the fast path does not reach
// the OS keyring on every call; Close releases it.
type TokenSource struct {
	root      string
	transport http.RoundTripper
	keyring   credentialbackend.Keyring
	now       func() time.Time
	onWarning func(WarningKind)
	// verifier caches the JWKS across refreshes by this source.
	verifier *idTokenVerifier

	// storeMu guards store, storeRoot, closeGen, and proactiveBackoffUntil.
	// Reads of the cached store run under RLock so Close never closes it
	// mid-call; storeMu is never held across withStoreLock or network I/O.
	storeMu               sync.RWMutex
	store                 credentialstore.Store
	storeRoot             string
	closeGen              uint64
	proactiveBackoffUntil time.Time

	// afterTokenResponse is a test hook run under the store lock once the
	// token endpoint has answered; nil in production.
	afterTokenResponse func(context.Context)
}

var _ BearerSource = (*TokenSource)(nil)

// NewTokenSource validates opts and returns a TokenSource. It touches no
// state until first use.
func NewTokenSource(opts TokenSourceOptions) (*TokenSource, error) {
	if !credentialbackend.CleanAbs(opts.Root) {
		return nil, stateErr()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &TokenSource{
		root:      opts.Root,
		transport: opts.Transport,
		keyring:   opts.Keyring,
		now:       now,
		onWarning: opts.OnWarning,
		verifier:  newIDTokenVerifier(opts.Transport, now),
	}, nil
}

// AccessToken returns a current access token, refreshing it under
// .chatgpt-store.lock once it is within refreshSkew of expiry (or past a
// later server-advised earliest refresh time).
func (s *TokenSource) AccessToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	canonical, root, err := credentialbackend.OpenPrivateRoot(s.root, false)
	if errors.Is(err, os.ErrNotExist) {
		s.resetStore()
		return "", ErrNotEnrolled
	}
	if err != nil {
		return "", err
	}
	_, active, err := usableRegistration(root)
	_ = root.Close()
	if errors.Is(err, ErrNotEnrolled) || errors.Is(err, ErrSignedOut) {
		s.resetStore()
	}
	if err != nil {
		return "", err
	}
	rec, err := s.get(ctx, canonical, []byte(active.ClientID))
	switch {
	case err == nil:
		bundle, err := decodeTokenBundle(rec.Value)
		if err != nil {
			return "", err
		}
		now := s.now()
		if now.Before(refreshAt(bundle)) || (now.Before(bundle.expiresAt) && s.inProactiveBackoff(now)) {
			return bundle.accessToken, nil
		}
	case errors.Is(err, credentialstore.ErrNotFound), errors.Is(err, credentialstore.ErrCorrupt), errors.Is(err, credentialbackend.ErrKeyNotFound):
		// A missing or unreadable record (or deleted keyring entry) is resolved under the lock.
	default:
		return "", err
	}
	return s.refresh(ctx, "", false)
}

// Close releases the cached credential store handle. It is idempotent and
// safe for concurrent use; a later call reopens the store.
func (s *TokenSource) Close() error {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	s.closeGen++
	s.proactiveBackoffUntil = time.Time{}
	if s.store == nil {
		return nil
	}
	err := s.store.Close()
	s.store, s.storeRoot = nil, ""
	return err
}

// RefreshRejected returns a token other than rejectedToken, refreshing unless
// a sibling already replaced it with one that is still fresh.
func (s *TokenSource) RefreshRejected(ctx context.Context, rejectedToken string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.refresh(ctx, rejectedToken, true)
}

// --- File-private state and helpers ---

const (
	// refreshSkew is how long before expiry an access token is proactively
	// refreshed.
	refreshSkew = 5 * time.Minute
	// proactiveRefreshBackoff bounds how soon after a transient proactive
	// refresh failure this TokenSource retries while the current access token
	// is still unexpired.
	proactiveRefreshBackoff = 30 * time.Second
	// defaultRefreshLifetime is the bounded access-token lifetime assumed when
	// a refresh response omits expires_in (RFC 6749 §5.1 marks it RECOMMENDED).
	defaultRefreshLifetime = time.Hour
)

// refreshState is what one locked refresh reads and writes.
type refreshState struct {
	root   *os.Root
	regs   registrations
	active registration
	store  credentialstore.Store
	key    []byte
}

// writeActive persists st.active into registrations.json.
func (st *refreshState) writeActive() error {
	st.regs.Registrations[st.active.ClientID] = st.active
	return writeRegistrations(st.root, st.regs)
}

// exchange runs the refresh grant and persists its result. The caller holds
// .chatgpt-store.lock. Everything from the token request on runs detached
// from caller cancellation so a rotated refresh token is never lost.
func (s *TokenSource) exchange(ctx context.Context, st *refreshState, loaded credentialstore.Record, bundle TokenBundle, reactive bool) (string, error) {
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
	defer cancel()
	resp, err := postTokenForm(bgCtx, s.transport, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {bundle.refreshToken},
		"client_id":     {st.active.ClientID},
		"resource":      {APIBaseURL},
	})
	if s.afterTokenResponse != nil {
		s.afterTokenResponse(bgCtx)
	}
	if err != nil {
		return s.refreshFailed(bgCtx, st, loaded.Version, bundle, reactive, err)
	}
	now := s.now().UTC()
	lifetime, validLifetime := refreshLifetime(resp)
	if resp.AccessToken == "" || !strings.EqualFold(resp.TokenType, "Bearer") || !validLifetime {
		// Persist a newly rotated refresh_token before failing so the next
		// refresh does not replay a token the server has already spent.
		if resp.RefreshToken != "" && resp.RefreshToken != bundle.refreshToken {
			preserved := bundle
			preserved.refreshToken = resp.RefreshToken
			preserved.savedAt = now
			committed, adopted, saveErr := s.putOrAdopt(bgCtx, st, preserved, loaded.Version)
			if saveErr != nil {
				return "", saveErr
			}
			if adopted != "" {
				s.clearProactiveBackoff()
				return adopted, nil
			}
			loaded, bundle = committed, preserved
		}
		return s.refreshFailed(bgCtx, st, loaded.Version, bundle, reactive,
			fmt.Errorf("chatgpt: token response: %w", errMalformedResponse))
	}

	scopes := slices.Clone(bundle.scopes)
	scopeGranted := strings.TrimSpace(resp.Scope) != ""
	if scopeGranted {
		scopes = parseScopes(resp.Scope)
	}
	rotated := TokenBundle{
		accessToken: resp.AccessToken,
		// RFC 6749 §6: an omitted refresh_token keeps the current one.
		refreshToken:      cmp.Or(resp.RefreshToken, bundle.refreshToken),
		idToken:           bundle.idToken,
		tokenType:         "Bearer",
		expiresAt:         now.Add(lifetime),
		earliestRefreshAt: resp.EarliestRefreshAt.Time,
		scopes:            scopes,
		savedAt:           now,
	}
	// Persist before verifying a refreshed id_token so the rotated refresh
	// token survives any later failure.
	committed, adopted, err := s.putOrAdopt(bgCtx, st, rotated, loaded.Version)
	if err != nil {
		return "", err
	}
	s.clearProactiveBackoff()
	if adopted != "" {
		return adopted, nil
	}
	// The id_token check precedes the scope check so a changed identity
	// signs out rather than merely disabling plan usage.
	if resp.IDToken != "" {
		rotated.idToken = resp.IDToken
		if adopted, err := s.applyRefreshedIDToken(bgCtx, st, rotated, committed.Version); err != nil || adopted != "" {
			return adopted, err
		}
	}
	if scopeGranted && !planUsageEnabled(scopes) {
		st.active.PlanUsageEnabled = false
		st.active.UpdatedAt = now
		if err := st.writeActive(); err != nil {
			return "", err
		}
		return "", ErrPlanUsageNotEnabled
	}
	return rotated.accessToken, nil
}

// refreshAt is when bundle should be refreshed: refreshSkew before expiry,
// or a server-advised earliest refresh time that falls between then and
// expiry.
func refreshAt(b TokenBundle) time.Time {
	at := b.expiresAt.Add(-refreshSkew)
	if e := b.earliestRefreshAt; !e.IsZero() && e.After(at) && e.Before(b.expiresAt) {
		at = e
	}
	return at
}

// usableRegistration reads the active registration, mapping missing state to
// ErrNotEnrolled and unusable registrations to their sentinels.
func usableRegistration(root *os.Root) (registrations, registration, error) {
	regs, err := readRegistrations(root)
	if errors.Is(err, os.ErrNotExist) {
		return registrations{}, registration{}, ErrNotEnrolled
	}
	if err != nil {
		return registrations{}, registration{}, err
	}
	active, ok := regs.active()
	switch {
	case !ok:
		return registrations{}, registration{}, ErrNotEnrolled
	case active.SignedOut:
		return registrations{}, registration{}, ErrSignedOut
	case !active.PlanUsageEnabled:
		return registrations{}, registration{}, ErrPlanUsageNotEnabled
	}
	return regs, active, nil
}

// get reads key through the cached store, opening it on first use. A cached
// handle that reports a corrupt, missing, unavailable, or closed record may
// predate a keyring rotation or backend recreation, so it is reopened once.
func (s *TokenSource) get(ctx context.Context, canonical string, key []byte) (credentialstore.Record, error) {
	rec, cached, err := s.getOnce(ctx, canonical, key)
	if cached && (errors.Is(err, credentialstore.ErrCorrupt) || errors.Is(err, credentialstore.ErrNotFound) ||
		errors.Is(err, credentialstore.ErrUnavailable) || errors.Is(err, credentialstore.ErrClosed)) {
		s.resetStore()
		rec, _, err = s.getOnce(ctx, canonical, key)
	}
	return rec, err
}

// getOnce reads key through the cached store for canonical, or opens, reads,
// and caches a new one; cached reports which.
func (s *TokenSource) getOnce(ctx context.Context, canonical string, key []byte) (rec credentialstore.Record, cached bool, err error) {
	s.storeMu.RLock()
	if s.store != nil && s.storeRoot == canonical {
		defer s.storeMu.RUnlock()
		rec, err := s.store.Get(ctx, key)
		return rec, true, err
	}
	gen := s.closeGen
	s.storeMu.RUnlock()
	store, _, err := credentialbackend.OpenExisting(ctx, canonical, backendConfig(s.keyring))
	if err != nil {
		return credentialstore.Record{}, false, err
	}
	// The new handle is unshared until installed below.
	rec, err = store.Get(ctx, key)
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	if s.closeGen != gen {
		// Close ran while OpenExisting/Get was in flight; do not reinstall.
		_ = store.Close()
		return rec, false, err
	}
	if s.store != nil {
		_ = s.store.Close()
	}
	s.store, s.storeRoot = store, canonical
	return rec, false, err
}

// resetStore drops the cached store handle.
func (s *TokenSource) resetStore() { _ = s.Close() }

// refresh reloads state under .chatgpt-store.lock and refreshes unless a
// sibling already did.
func (s *TokenSource) refresh(ctx context.Context, rejected string, reactive bool) (string, error) {
	var token string
	err := withStoreLock(ctx, s.root, false, func(canonical string, root *os.Root) error {
		regs, active, err := usableRegistration(root)
		if err != nil {
			return err
		}
		key := []byte(active.ClientID)
		store, rec, err := loadRecord(ctx, canonical, key, s.keyring)
		if errors.Is(err, credentialstore.ErrCorrupt) || errors.Is(err, credentialbackend.ErrKeyNotFound) {
			// A freshly opened store still cannot authenticate the record (or
			// the keyring entry was deleted). Sign out so the operator is
			// prompted to sign in, which replaces the record.
			if markErr := markSignedOut(root, regs, active, s.now()); markErr != nil {
				return markErr
			}
			return fmt.Errorf("chatgpt: %w: %w", ErrSignedOut, err)
		}
		if err != nil {
			return err
		}
		if store != nil {
			defer func() { _ = store.Close() }()
		}
		if rec == nil {
			// Crash window: tokens were removed but the registration was
			// not yet marked signed out. Finish that now.
			if err := markSignedOut(root, regs, active, s.now()); err != nil {
				return err
			}
			return ErrSignedOut
		}
		bundle, err := decodeTokenBundle(rec.Value)
		if err != nil {
			return err
		}
		now := s.now()
		if (now.Before(refreshAt(bundle)) && (!reactive || bundle.accessToken != rejected)) ||
			(!reactive && now.Before(bundle.expiresAt) && s.inProactiveBackoff(now)) {
			token = bundle.accessToken
			return nil
		}
		st := &refreshState{root: root, regs: regs, active: active, store: store, key: key}
		token, err = s.exchange(ctx, st, *rec, bundle, reactive)
		return err
	})
	if errors.Is(err, os.ErrNotExist) {
		err = ErrNotEnrolled
	}
	if errors.Is(err, ErrNotEnrolled) || errors.Is(err, ErrSignedOut) {
		s.resetStore()
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

// markSignedOut records active as signed out. The caller holds the store lock.
func markSignedOut(root *os.Root, regs registrations, active registration, now time.Time) error {
	active.SignedOut = true
	active.UpdatedAt = now.UTC()
	regs.Registrations[active.ClientID] = active
	return writeRegistrations(root, regs)
}

// refreshFailed classifies a failed refresh grant. invalid_client is
// permanent and changes nothing; a terminal code signs out; anything else is
// treated as transient and keeps the stored tokens.
func (s *TokenSource) refreshFailed(ctx context.Context, st *refreshState, version credentialstore.Version,
	bundle TokenBundle, reactive bool, err error,
) (string, error) {
	var oe *oauthError
	switch {
	case errors.Is(err, ErrInvalidClient):
		return "", err
	case errors.As(err, &oe) && slices.Contains(terminalRefreshErrors, oe.Code):
		return "", s.signOutTerminal(ctx, st, version, ErrSignedOut)
	case !reactive && s.now().Before(bundle.expiresAt):
		// A proactive refresh may keep using the unexpired token; back off
		// briefly so callers do not queue behind repeated failed attempts.
		s.setProactiveBackoff(s.now().Add(proactiveRefreshBackoff))
		return bundle.accessToken, nil
	default:
		return "", fmt.Errorf("%w: %w", ErrTransientRefresh, err)
	}
}

// applyRefreshedIDToken verifies a refreshed id_token against the
// registration and, when valid, stores rotated (which carries it) over
// version. A transient verification failure keeps the prior verified
// id_token; any other failure signs out. A non-empty adopted is a newer
// bundle's access token won by a concurrent writer.
func (s *TokenSource) applyRefreshedIDToken(ctx context.Context, st *refreshState, rotated TokenBundle,
	version credentialstore.Version,
) (adopted string, err error) {
	verified, err := s.verifier.verifyIDToken(ctx, rotated.idToken, idTokenExpectations{
		ClientID: st.active.ClientID, ExpectedSubject: st.active.Subject,
	})
	switch {
	case err == nil:
	case isTransientIDTokenError(err):
		emitWarning(s.onWarning, WarningRefreshIDTokenSkipped)
		return "", nil
	case errors.Is(err, ErrIdentityMismatch):
		return "", s.signOutTerminal(ctx, st, version, fmt.Errorf("chatgpt: %w: %w", ErrSignedOut, ErrIdentityMismatch))
	default:
		return "", s.signOutTerminal(ctx, st, version, ErrSignedOut)
	}
	if _, adopted, err := s.putOrAdopt(ctx, st, rotated, version); err != nil || adopted != "" {
		return adopted, err
	}
	if verified.Email != "" && verified.Email != st.active.Email {
		st.active.Email = verified.Email
		st.active.UpdatedAt = rotated.savedAt
		return "", st.writeActive()
	}
	return "", nil
}

// putOrAdopt CAS-writes bundle over expected. On a version conflict it adopts
// the newer committed bundle, returning its access token in adopted, and
// never replays the spent refresh token.
func (s *TokenSource) putOrAdopt(ctx context.Context, st *refreshState, bundle TokenBundle,
	expected credentialstore.Version,
) (committed credentialstore.Record, adopted string, err error) {
	encoded, err := encodeTokenBundle(bundle)
	if err != nil {
		return credentialstore.Record{}, "", err
	}
	committed, err = st.store.Put(ctx, st.key, encoded, &expected)
	if errors.Is(err, credentialstore.ErrNotFound) {
		return credentialstore.Record{}, "", ErrSignedOut
	}
	if !errors.Is(err, credentialstore.ErrConflict) {
		return committed, "", err
	}
	rec, err := st.store.Get(ctx, st.key)
	if errors.Is(err, credentialstore.ErrNotFound) {
		return credentialstore.Record{}, "", ErrSignedOut
	}
	if err != nil {
		return credentialstore.Record{}, "", err
	}
	newer, err := decodeTokenBundle(rec.Value)
	if err != nil {
		return credentialstore.Record{}, "", err
	}
	emitWarning(s.onWarning, WarningRefreshConflictAdopted)
	return rec, newer.accessToken, nil
}

// refreshLifetime returns the access-token lifetime for a refresh response,
// falling back to defaultRefreshLifetime when expires_in is omitted.
func refreshLifetime(resp tokenResponse) (time.Duration, bool) {
	if resp.ExpiresIn == nil {
		return defaultRefreshLifetime, true
	}
	if *resp.ExpiresIn <= 0 || *resp.ExpiresIn > maxExpiresIn {
		return 0, false
	}
	return time.Duration(*resp.ExpiresIn) * time.Second, true
}

func (s *TokenSource) inProactiveBackoff(now time.Time) bool {
	s.storeMu.RLock()
	until := s.proactiveBackoffUntil
	s.storeMu.RUnlock()
	return !until.IsZero() && now.Before(until)
}

func (s *TokenSource) setProactiveBackoff(until time.Time) {
	s.storeMu.Lock()
	s.proactiveBackoffUntil = until
	s.storeMu.Unlock()
}

func (s *TokenSource) clearProactiveBackoff() {
	s.storeMu.Lock()
	s.proactiveBackoffUntil = time.Time{}
	s.storeMu.Unlock()
}

// signOutTerminal CAS-deletes the record at version and, only when that
// delete succeeded, marks the registration signed out; a failed delete means
// a newer sign-in replaced the record. It returns result unless writing the
// registration fails.
func (s *TokenSource) signOutTerminal(ctx context.Context, st *refreshState, version credentialstore.Version, result error) error {
	if st.store.Delete(ctx, st.key, version) == nil {
		if err := markSignedOut(st.root, st.regs, st.active, s.now()); err != nil {
			return err
		}
	}
	return result
}
