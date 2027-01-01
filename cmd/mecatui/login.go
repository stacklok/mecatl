// login.go implements remote OIDC login and shared provider-login helpers.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/internal/adapter/clientauth"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/internal/flaghelp"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

const (
	savedLoginCallbackTimeout  = 5 * time.Minute
	nativeLLMEnrollmentTimeout = 5 * time.Minute
)

var (
	executeRemoteLogin          = runSelectedRemoteLogin
	newRemoteLoginRuntime       = oauthlogin.New
	prepareSavedLogin           = prepareSavedRemoteLogin
	prepareExistingSavedLogin   = prepareExistingSavedRemoteLogin
	discoverRemoteResource      = discoverWithPublicBootstrap
	confirmDiscoveredEnrollment = confirmDiscoveredLogin
)

const (
	defaultOIDCScopes = "openid,profile,offline_access"
	issuerCAFlag      = "tls-ca"
	serverCAFlag      = "server-tls-ca"
)

type caFlagName string

type discoveredEnrollment struct {
	Resource    string
	MetadataURL string
	Connection  clientauth.Connection
}

type notifyContextFunc func(context.Context, ...os.Signal) (context.Context, context.CancelFunc)

// newSavedLoginContext owns the post-TUI login lifetime. It deliberately does
// not inherit Bubble Tea's already-cancelled context.
func newSavedLoginContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return newSavedLoginContextWithNotifier(timeout, signal.NotifyContext)
}

func newSavedLoginContextWithNotifier(timeout time.Duration, notify notifyContextFunc) (context.Context, context.CancelFunc) {
	parent, stop := notify(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(parent, timeout)
	return ctx, func() {
		cancel()
		stop()
	}
}

func runRemoteLogin(sel profileSelection, address string, args []string) error {
	fs := flag.NewFlagSet("mecatui login", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var issuer, clientID, audience, tlsCA, serverTLSCA, grpcTarget string
	var privateIssuer bool
	var noBrowser bool
	var scopes, credentialStore string
	var timeout time.Duration
	var trailing profileSelection
	registerProfileFlags(fs, &trailing)
	fs.StringVar(&credentialStore, "credential-store", "auto", "credential backend: auto, keyring, or file (pinned per local store root)")
	fs.StringVar(&issuer, "issuer", "", "HTTPS OIDC issuer")
	fs.StringVar(&clientID, "client-id", "", "public OIDC client ID")
	fs.StringVar(&audience, "audience", "", "OIDC token audience")
	fs.StringVar(&tlsCA, "tls-ca", "", "path to a PEM CA bundle for issuer verification (replaces system roots in public mode)")
	fs.StringVar(&serverTLSCA, "server-tls-ca", "", "path to a PEM CA bundle for saved gRPC server verification")
	fs.StringVar(&grpcTarget, "grpc-target", "", "gRPC transport target for protected-resource discovery")
	fs.BoolVar(&privateIssuer, "private-issuer", false, "allow only private issuer addresses; requires --tls-ca")
	fs.StringVar(&scopes, "scopes", defaultOIDCScopes, "comma-separated OIDC scopes to request (explicit identity login only)")
	fs.BoolVar(&noBrowser, "no-browser", false, "print the OIDC authorization URL instead of opening a browser, then wait for the loopback callback (headless/SSH use)")
	fs.DurationVar(&timeout, "callback-timeout", 5*time.Minute, "maximum time to wait for the loopback OAuth callback")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: mecatui login ADDRESS [--issuer HTTPS_URL --client-id ID --audience AUDIENCE] [--grpc-target HOST:PORT] [--server-tls-ca PEM]")
		flaghelp.PrintDefaults(fs.Output(), fs)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateRemoteLoginOptions(fs.NArg(), timeout, credentialStore); err != nil {
		return err
	}
	paths, err := resolveMergedProfilePaths(sel, trailing)
	if err != nil {
		return err
	}
	root := paths.ClientAuthDir()
	storeMode := credentialbackend.Mode(credentialStore)
	serverCAFile, err := resolveCAFlag(serverTLSCA, serverCAFlag)
	if err != nil {
		return err
	}
	explicitIssuer := flagWasSet(fs, "issuer")
	explicitClientID := flagWasSet(fs, "client-id")
	explicitAudience := flagWasSet(fs, "audience")
	explicitIdentity := explicitIssuer || explicitClientID || explicitAudience
	if !explicitIdentity {
		if tlsCA != "" || privateIssuer {
			return errors.New("login: --tls-ca and --private-issuer require explicit --issuer, --client-id, and --audience")
		}
		return runDiscoveredRemoteLogin(
			root,         // clientAuthDir
			address,      // resourceAddress
			grpcTarget,   // discoveryGRPCTargetOverride
			serverCAFile, // savedServerCAFile
			flagWasSet(fs, "scopes"), noBrowser, timeout, storeMode,
		)
	}
	if issuer == "" || clientID == "" || audience == "" {
		return errors.New("login: --issuer, --client-id, and --audience are required together")
	}
	if grpcTarget != "" {
		return errors.New("login: --grpc-target is only valid with protected-resource discovery")
	}
	if privateIssuer && tlsCA == "" {
		return errors.New("login: --private-issuer requires --tls-ca")
	}
	issuerCAFile, err := resolveCAFlag(tlsCA, issuerCAFlag)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	policy := clientauth.IssuerAddressPolicyPublic
	if privateIssuer {
		policy = clientauth.IssuerAddressPolicyPrivate
	}
	conn := clientauth.Connection{Identity: clientauth.Identity{Target: address, Issuer: issuer, ClientID: clientID, Audience: audience, RedirectURI: oauthlogin.ExactRedirectURL, Scopes: splitScopes(scopes)}, IssuerCAFile: issuerCAFile, ServerCAFile: serverCAFile, IssuerAddressPolicy: policy}
	if err := executeRemoteLogin(ctx, root, conn, noBrowser, storeMode); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "login cancelled")
			return nil
		}
		return fmt.Errorf("login: %w", err)
	}
	fmt.Fprintln(os.Stderr, "login successful")
	return nil
}

func validateRemoteLoginOptions(extra int, timeout time.Duration, credentialStore string) error {
	if extra != 0 {
		return errors.New("login: unexpected arguments after ADDRESS; usage: mecatui login ADDRESS")
	}
	if timeout <= 0 {
		return errors.New("login: a positive --callback-timeout is required")
	}
	if credentialStore != "auto" && credentialStore != "keyring" && credentialStore != "file" {
		return errors.New("login: --credential-store must be auto, keyring, or file")
	}
	return nil
}

func resolveCAFlag(path string, name caFlagName) (string, error) {
	if path == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("login: resolve --%s: %w", name, err)
	}
	return filepath.Clean(absolute), nil
}

func runDiscoveredRemoteLogin(root, address, grpcTarget, serverCAFile string, scopesExplicit, noBrowser bool, timeout time.Duration, storeMode credentialbackend.Mode) error {
	if scopesExplicit {
		return errors.New("login: --scopes is only valid with explicit --issuer, --client-id, and --audience")
	}
	resource, err := parseProtectedResource(address)
	if err != nil {
		return errors.New("login: --issuer, --client-id, and --audience are required for a non-resource address")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	discoverCtx, cancelDiscover := context.WithTimeout(ctx, timeout)
	discovered, err := discoverRemoteResource(discoverCtx, resource)
	cancelDiscover()
	if err != nil {
		return errors.New("login: protected-resource discovery failed")
	}
	selectedScopes, err := discoveredScopes(discovered, scopesExplicit)
	if err != nil {
		return errors.New("login: invalid --scopes")
	}
	enrollment, err := discoveredEnrollmentFrom(discovered, grpcTarget, selectedScopes)
	if err != nil {
		return errors.New("login: protected-resource discovery returned an invalid enrollment profile")
	}
	enrollment.Connection.ServerCAFile = serverCAFile
	if !savedDiscoveredEnrollmentMatches(root, enrollment) {
		confirmed, err := confirmDiscoveredEnrollment(os.Stdin, os.Stderr, enrollment)
		if err != nil {
			return fmt.Errorf("login: confirmation failed: %w", err)
		}
		if !confirmed {
			return errors.New("login: discovered enrollment was not confirmed")
		}
	}
	loginCtx, cancelLogin := context.WithTimeout(ctx, timeout)
	defer cancelLogin()
	if err := executeRemoteLogin(loginCtx, root, enrollment.Connection, noBrowser, storeMode); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "login cancelled")
			return nil
		}
		return fmt.Errorf("login: %w", err)
	}
	fmt.Fprintln(os.Stderr, "login successful")
	return nil
}

func savedDiscoveredEnrollmentMatches(root string, enrollment discoveredEnrollment) bool {
	registry, err := clientauth.OpenExistingRegistry(root)
	if err != nil {
		return false
	}
	saved, err := registry.Find(enrollment.Resource)
	if err != nil {
		return false
	}
	conn := enrollment.Connection
	return saved.Identity.Equal(conn.Identity) &&
		saved.ResourceURL == conn.ResourceURL &&
		saved.IssuerCAFile == conn.IssuerCAFile &&
		saved.ServerCAFile == conn.ServerCAFile &&
		saved.IssuerAddressPolicy == conn.IssuerAddressPolicy
}

func discoverWithPublicBootstrap(ctx context.Context, resource protectedResource) (discoveredResource, error) {
	return discoverProtectedResource(ctx, resource, nil)
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

func discoveredScopes(discovered discoveredResource, explicitSet bool) ([]string, error) {
	if explicitSet {
		return nil, errDiscoveryRejected
	}
	if !discovered.ScopesPresent {
		return splitScopes(defaultOIDCScopes), nil
	}
	if len(discovered.Scopes) == 0 {
		return nil, errDiscoveryRejected
	}
	result := slices.Clone(discovered.Scopes)
	slices.Sort(result)
	for n, scope := range result {
		if !validScope(scope) || n > 0 && scope == result[n-1] {
			return nil, errDiscoveryRejected
		}
	}
	return result, nil
}

func discoveredEnrollmentFrom(discovered discoveredResource, grpcTarget string, scopes []string) (discoveredEnrollment, error) {
	target := discovered.GRPCTarget
	if grpcTarget != "" {
		target = grpcTarget
	}
	identity := clientauth.Identity{Target: target, Issuer: discovered.Issuer, ClientID: discovered.ClientID, Audience: discovered.Audience, RedirectURI: oauthlogin.ExactRedirectURL, Scopes: slices.Clone(scopes)}
	identity, err := identity.Canonical()
	if err != nil {
		return discoveredEnrollment{}, err
	}
	return discoveredEnrollment{Resource: discovered.Resource, MetadataURL: discovered.MetadataURL, Connection: clientauth.Connection{Identity: identity, ResourceURL: discovered.Resource, IssuerAddressPolicy: clientauth.IssuerAddressPolicyPublic, IdentityBrokerSignIn: discovered.IdentityBrokerSignIn}}, nil
}

func confirmDiscoveredLogin(in io.Reader, out io.Writer, enrollment discoveredEnrollment) (bool, error) {
	if !safeDiscoveredEnrollment(enrollment) {
		return false, errDiscoveryRejected
	}
	if _, err := fmt.Fprintf(out, "Discovered protected resource:\n  resource: %s\n  metadata: %s\n  issuer: %s\n  audience: %s\n  client ID: %s\n  scopes: %s\n  gRPC target: %s\n", enrollment.Resource, enrollment.MetadataURL, enrollment.Connection.Identity.Issuer, enrollment.Connection.Identity.Audience, enrollment.Connection.Identity.ClientID, strings.Join(enrollment.Connection.Identity.Scopes, ","), enrollment.Connection.Identity.Target); err != nil {
		return false, err
	}
	if enrollment.Connection.ServerCAFile != "" {
		if _, err := fmt.Fprintf(out, "  server TLS CA: %s\n", enrollment.Connection.ServerCAFile); err != nil {
			return false, err
		}
	}
	if _, err := fmt.Fprint(out, "Continue with browser login? [y/N]: "); err != nil {
		return false, err
	}
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer = strings.TrimSpace(answer)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
}

func safeDiscoveredEnrollment(enrollment discoveredEnrollment) bool {
	values := []string{
		enrollment.Resource,
		enrollment.MetadataURL,
		enrollment.Connection.Identity.Issuer,
		enrollment.Connection.Identity.Audience,
		enrollment.Connection.Identity.ClientID,
		enrollment.Connection.Identity.Target,
		strings.Join(enrollment.Connection.Identity.Scopes, ","),
	}
	if enrollment.Connection.ServerCAFile != "" {
		values = append(values, enrollment.Connection.ServerCAFile)
	}
	for _, value := range values {
		if !safeDisplayValue(value) {
			return false
		}
	}
	return true
}

// preparedSavedLogin owns the local handles proven usable before interactive OIDC.
// Its store must remain open until enrollment completes.
type preparedSavedLogin struct {
	registry *clientauth.Registry
	creds    *clientauth.Credentials
	close    func()
	// expectedTarget, when non-nil, is the target's connection snapshot taken
	// HERE, before the interactive browser OAuth exchange runs (which can
	// take arbitrarily long). It is threaded into Enroll as
	// EnrollmentConfig.ExpectedTarget so a concurrent logout for the same
	// target during that wait is detected rather than silently resurrected.
	// nil for a fresh enrollment, which has no prior state to preserve.
	expectedTarget *[]clientauth.Connection
	// expectedCredential is the SAME identity's own credential snapshot taken
	// at the same preflight time -- see EnrollmentConfig.ExpectedCredential;
	// expectedTarget alone cannot detect a newer credential enrolled for the
	// identical identity.
	expectedCredential *clientauth.ExpectedCredentialState
}

func storageUnavailable(stage client.AuthStorageStage) error {
	return &client.AuthError{Reason: client.AuthStorageUnavailable, StorageStage: stage}
}

func credentialStorageUnavailable(err error) error {
	if errors.Is(err, credentialbackend.ErrKeyUnavailable) && !errors.Is(err, credentialstore.ErrUnavailable) {
		return storageUnavailable(client.AuthStorageKeyring)
	}
	return storageUnavailable(client.AuthStorageCredentialStore)
}

func prepareSavedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection) (preparedSavedLogin, error) {
	return prepareSelectedRemoteLogin(ctx, root, conn, credentialbackend.ModeAuto)
}

// prepareSelectedRemoteLogin opens (creating when missing) the clientauth state
// under root. A missing root — a fresh named or custom profile, possibly several
// levels deep — is created owner-only with symlinked components rejected.
func prepareSelectedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection, mode credentialbackend.Mode) (preparedSavedLogin, error) {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) { //nolint:gosec // operator-selected profile clientauth root; created owner-only without following symlinks.
		if err := credentialstore.EnsurePrivateRoot(root); err != nil {
			return preparedSavedLogin{}, storageUnavailable(client.AuthStorageConfigDirectory)
		}
	}
	selection, err := clientauth.ResolveCredentialStore(ctx, root, mode)
	if err != nil {
		return preparedSavedLogin{}, err
	}
	if selection.NewlyPinned && selection.Backend == credentialbackend.BackendFile {
		fmt.Fprintln(os.Stderr, "Using file-backed credential storage (owner-only permissions).")
	}
	registry, err := clientauth.OpenRegistry(root)
	if err != nil {
		return preparedSavedLogin{}, storageUnavailable(client.AuthStorageConfigDirectory)
	}
	store, err := clientauth.OpenCredentialStore(ctx, root, selection.Backend)
	if err != nil {
		return preparedSavedLogin{}, credentialStorageUnavailable(err)
	}
	closeStore := func() { _ = store.Close() }
	creds, err := clientauth.NewCredentials(store)
	if err != nil {
		closeStore()
		return preparedSavedLogin{}, storageUnavailable(client.AuthStorageCredentialStore)
	}
	// Snapshot the target/credential state now, BEFORE the caller's interactive
	// browser wait: this route serves both a fresh enrollment (nothing to
	// snapshot yet -- Found:false / an empty target list is itself a valid CAS
	// baseline) and a rediscovery of an already-enrolled resource, and only the
	// snapshot closes the gap where a concurrent logout removes that enrollment
	// while the browser exchange is in flight, which would otherwise let
	// completion resurrect the removed row.
	expectedTarget, expectedCredential, err := snapshotSavedLoginState(ctx, conn, registry, creds)
	if err != nil {
		closeStore()
		return preparedSavedLogin{}, err
	}
	return preparedSavedLogin{registry: registry, creds: creds, close: closeStore, expectedTarget: expectedTarget, expectedCredential: expectedCredential}, nil
}

// snapshotSavedLoginState captures the CAS preconditions Enroll needs to reject
// a commit that races a concurrent logout/re-enrollment of the same target: the
// credential state for conn.Identity and every existing registry row for its
// (canonicalized) target, both read at preflight time.
func snapshotSavedLoginState(ctx context.Context, conn clientauth.Connection, registry *clientauth.Registry, creds *clientauth.Credentials) (*[]clientauth.Connection, *clientauth.ExpectedCredentialState, error) {
	rec, loadErr := creds.Load(ctx, conn.Identity)
	var expectedCredential *clientauth.ExpectedCredentialState
	switch {
	case loadErr == nil:
		expectedCredential = &clientauth.ExpectedCredentialState{Found: true, Version: rec.Version}
	case errors.Is(loadErr, credentialstore.ErrNotFound):
		expectedCredential = &clientauth.ExpectedCredentialState{Found: false}
	case errors.Is(loadErr, clientauth.ErrCorrupt):
		// Enroll's corrupt-record repair path may still run, but only if the
		// record is STILL corrupt at commit time -- if another process
		// repaired or replaced it while this sign-in's browser flow was open,
		// this stale sign-in must not overwrite that.
		expectedCredential = &clientauth.ExpectedCredentialState{Corrupt: true}
	default:
		return nil, nil, storageUnavailable(client.AuthStorageCredentialStore)
	}
	all, err := registry.List()
	if err != nil {
		return nil, nil, storageUnavailable(client.AuthStorageRegistry)
	}
	var expected []clientauth.Connection
	// Canonicalize defensively (matching Enroll's own discipline) rather than
	// trust the caller's conn.Identity.Target is already canonical -- a
	// mismatch here would silently see zero existing entries and misreport
	// every login as a changed target.
	target := conn.Identity.Target
	if canon, canonErr := conn.Identity.Canonical(); canonErr == nil {
		target = canon.Target
	}
	for _, existing := range all {
		if existing.Identity.Target == target {
			expected = append(expected, existing)
		}
	}
	return &expected, expectedCredential, nil
}

// prepareExistingSavedRemoteLogin opens only existing saved-target state. It is
// used by TUI reauthentication so a broken or removed local store is recovered
// in the UI rather than starting an enrollment browser flow.
func prepareExistingSavedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection) (preparedSavedLogin, error) {
	registry, err := clientauth.OpenExistingRegistry(root)
	if err != nil {
		return preparedSavedLogin{}, storageUnavailable(client.AuthStorageConfigDirectory)
	}
	store, _, err := clientauth.OpenExistingCredentialStore(ctx, root)
	if err != nil {
		return preparedSavedLogin{}, credentialStorageUnavailable(err)
	}
	closeStore := func() { _ = store.Close() }
	creds, err := clientauth.NewCredentials(store)
	if err != nil {
		closeStore()
		return preparedSavedLogin{}, storageUnavailable(client.AuthStorageCredentialStore)
	}
	expectedTarget, expectedCredential, err := snapshotSavedLoginState(ctx, conn, registry, creds)
	if err != nil {
		closeStore()
		return preparedSavedLogin{}, err
	}
	return preparedSavedLogin{registry: registry, creds: creds, close: closeStore, expectedTarget: expectedTarget, expectedCredential: expectedCredential}, nil
}

// runSavedRemoteLogin performs the ordinary OIDC flow for an already-saved public
// target. It runs only after Bubble Tea has exited; neither the UI nor its restart
// intent receives OAuth material.
func runSelectedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection, noBrowser bool, mode credentialbackend.Mode) error {
	return runSavedRemoteLoginWith(ctx, conn, noBrowser, func(ctx context.Context, conn clientauth.Connection) (preparedSavedLogin, error) {
		return prepareSelectedRemoteLogin(ctx, root, conn, mode)
	})
}

func runSavedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection) error {
	return runSavedRemoteLoginWith(ctx, conn, false, func(ctx context.Context, conn clientauth.Connection) (preparedSavedLogin, error) {
		return prepareSavedLogin(ctx, root, conn)
	})
}

// runExistingSavedRemoteLogin reauthenticates a saved target without initializing
// replacement local storage.
func runExistingSavedRemoteLogin(ctx context.Context, root string, conn clientauth.Connection, noBrowser bool) error {
	return runSavedRemoteLoginWith(ctx, conn, noBrowser, func(ctx context.Context, conn clientauth.Connection) (preparedSavedLogin, error) {
		return prepareExistingSavedLogin(ctx, root, conn)
	})
}

func runSavedRemoteLoginWith(ctx context.Context, conn clientauth.Connection, noBrowser bool, prepare func(context.Context, clientauth.Connection) (preparedSavedLogin, error)) error {
	var ca []byte
	if conn.IssuerCAFile != "" {
		var err error
		ca, err = os.ReadFile(conn.IssuerCAFile)
		if err != nil {
			return storageUnavailable(client.AuthStorageTLSCA)
		}
	}
	prepared, err := prepare(ctx, conn)
	if err != nil {
		return err
	}
	defer prepared.close()

	opts := oauthlogin.Options{RedirectURL: oauthlogin.ExactRedirectURL}
	if noBrowser {
		opts.NoBrowser = true
		opts.URLWriter = os.Stderr
	}
	runtime, err := newRemoteLoginRuntime(opts)
	if err != nil {
		return fmt.Errorf("remote login unavailable: %w", err)
	}
	presenter := clientauth.PresenterFunc(func(ctx context.Context, authorizationURL string) (oauthlogin.Result, error) {
		var result oauthlogin.Result
		err := runtime.Authorize(ctx, conn.Identity.Issuer, func(ctx context.Context, _ string, present func(context.Context, string) (oauthlogin.Result, error)) error {
			var err error
			result, err = present(ctx, authorizationURL)
			return err
		})
		return result, err
	})
	token, err := clientauth.Login(ctx, clientauth.LoginConfig{Identity: conn.Identity, Presenter: presenter, IssuerAddressPolicy: conn.IssuerAddressPolicy, TrustedCAPEM: ca, IdentityBrokerSignIn: conn.IdentityBrokerSignIn})
	if err != nil {
		return signinError(err)
	}
	if err := clientauth.Enroll(ctx, conn, token, clientauth.EnrollmentConfig{Registry: prepared.registry, Credentials: prepared.creds, ExpectedTarget: prepared.expectedTarget, ExpectedCredential: prepared.expectedCredential}); err != nil {
		if errors.Is(err, clientauth.ErrTargetChanged) {
			return &client.AuthError{Reason: client.AuthTargetChanged}
		}
		return storageUnavailable(client.AuthStorageCredentialStore)
	}
	return nil
}

// splitScopes parses the --scopes list. An empty entry is dropped rather than
// sent as a zero-length scope, which providers reject.
func splitScopes(raw string) []string {
	parts := strings.Split(raw, ",")
	scopes := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			scopes = append(scopes, p)
		}
	}
	return scopes
}

// signinError reports the failing stage and, where the cause is a validation
// rule rather than provider-supplied text, the rule itself. No access token,
// refresh token, authorization code, or state value reaches this path.
func signinError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("remote sign-in timed out waiting for the OAuth callback: %w", err)
	case errors.Is(err, clientauth.ErrDiscovery),
		errors.Is(err, clientauth.ErrAuthorization),
		errors.Is(err, clientauth.ErrTokenExchange):
		return err
	}
	return errors.New("remote sign-in failed")
}
