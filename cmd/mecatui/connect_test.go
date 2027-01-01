package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/adrg/xdg"
	"github.com/golang-jwt/jwt/v5"
	"github.com/zalando/go-keyring"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
	"github.com/stacklok/mecatl/cmd/mecatui/ui"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/internal/adapter/clientauth"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

type connectRestartModel struct{ intent ui.ConnectRestartIntent }

type staticConnectController struct{ target string }

func (c staticConnectController) ListConnectTargets(context.Context) ([]ui.ConnectTarget, error) {
	return []ui.ConnectTarget{{Target: c.target}}, nil
}

func (connectRestartModel) Init() tea.Cmd                         { return nil }
func (m connectRestartModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return m, nil }
func (connectRestartModel) View() tea.View                        { return tea.View{} }

func (m connectRestartModel) ConnectRestartIntent() (ui.ConnectRestartIntent, bool) {
	return m.intent, true
}

func TestConnectRestartSuppressesFinalSessionHandoff(t *testing.T) {
	model := connectRestartModel{intent: ui.ConnectRestartIntent{Target: "remote.example:443", Action: ui.ConnectSaved}}
	if shouldWriteFinalSessionHandoff(model, nil, false) {
		t.Fatal("internal connect restart must not emit final-session handoff")
	}
	if shouldWriteFinalSessionHandoff(model, errors.New("exit"), false) {
		t.Fatal("internal connect restart must suppress handoff even when the prior UI had an error")
	}
}

func TestCanonicalSavedTargetFlowsThroughRecoveryRestart(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	root := filepath.Join(xdg.ConfigHome, "mecatl")
	registry, err := clientauth.OpenRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	conn := clientauth.Connection{
		Identity: clientauth.Identity{
			Target:      "MiXeD.Example:0443",
			Issuer:      "https://issuer.example",
			ClientID:    "client",
			Audience:    "audience",
			RedirectURI: "http://127.0.0.1:19876/oauth/callback",
			Scopes:      []string{"openid"},
		},
		IssuerCAFile: filepath.Join(xdg.ConfigHome, "issuer-ca-a.pem"),
	}
	if _, err := registry.Upsert(conn); err != nil {
		t.Fatal(err)
	}

	serverCA := filepath.Join(xdg.ConfigHome, "server-ca-b.pem")
	target, _, _, resolveErr := resolveTransport(t.Context(), config{
		transportMode:  modeConnect,
		connectAddress: "MIXED.EXAMPLE:00443",
		useTLS:         true,
		tlsCA:          serverCA,
	})
	if target != "mixed.example:443" {
		t.Fatalf("resolved target = %q, want canonical target", target)
	}
	reason, ok := client.AuthFailure(resolveErr, false)
	if !ok || reason != client.AuthStorageUnavailable {
		t.Fatalf("resolve error = %v, reason=%q ok=%v", resolveErr, reason, ok)
	}
	options := authRecoveryOptions(reason, target, "session-1", restartTransport{Target: target, TLSCAFile: serverCA})
	m := ui.New(ui.Deps{
		Connect:                savedConnectController{root: testClientAuthRoot()},
		ConnectOpen:            true,
		ConnectReason:          options.connectReason,
		ConnectTarget:          options.connectTarget,
		ConnectResumeSessionID: options.connectResumeSessionID,
		Theme:                  theme.New("aztec", theme.AztecPalette()),
		Ctx:                    t.Context(),
		NoAltScreen:            true,
	})
	model, _ := m.Update(m.Init()())
	m = model.(ui.Model)
	model, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = model.(ui.Model)
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = model.(ui.Model)
	model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	intent, ok := model.(ui.Model).ConnectRestartIntent()
	if !ok || intent.Target != target || intent.Action != ui.RetryAfterCleanup || intent.ResumeSessionID != "session-1" {
		t.Fatalf("canonical recovery intent = %#v, ok=%v", intent, ok)
	}

	var gotArgv []string
	var gotIssuerCA string
	err = restartFromConnectIntentWith([]string{"mecatui"}, intent, options.connectTransport, connectRestartOps{
		run: func(argv []string, _ runOptions) error { gotArgv = append([]string(nil), argv...); return nil },
		connection: func(gotTarget string) (clientauth.Connection, error) {
			return savedConnection(profilePaths{Mode: profileModeDefault, defaultAuthDir: testClientAuthRoot()}, gotTarget)
		},
		login: func(_ context.Context, got clientauth.Connection, _ bool) error {
			gotIssuerCA = got.IssuerCAFile
			return nil
		},
		loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
			return context.WithCancel(t.Context())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"mecatui", "connect", "mixed.example:443", "--tls", "--tls-ca", serverCA}
	if !slices.Equal(gotArgv, wantArgv) || gotIssuerCA != "" {
		t.Fatalf("restart argv=%q issuerCA=%q, want browser-free retry", gotArgv, gotIssuerCA)
	}
}

// TestDefaultConnectRestartOpsUsesExistingOnlyReauthLogin pins that
// restartFromConnectIntent's production wiring uses the existing-only
// reauthentication login, never the creating one -- a missing local
// keyring/store must not look like corruption and get silently replaced during a
// Reauthenticate restart -- and that it is bound to the profile's clientauth
// directory: a missing one is reported unavailable and never created.
func TestDefaultConnectRestartOpsUsesExistingOnlyReauthLogin(t *testing.T) {
	originalRuntime := newRemoteLoginRuntime
	t.Cleanup(func() { newRemoteLoginRuntime = originalRuntime })
	opened := false
	newRemoteLoginRuntime = func(oauthlogin.Options) (*oauthlogin.Runtime, error) {
		opened = true
		return nil, errors.New("runtime must not open")
	}
	root := filepath.Join(t.TempDir(), "profiles", "work")
	workPaths := profilePaths{Mode: profileModeNamed, Name: "work", ConfigDir: root}
	ops := defaultConnectRestartOps(workPaths)
	if _, err := ops.connection("remote.example:443"); err == nil {
		t.Fatal("saved connection found in an empty profile")
	} else if !strings.Contains(err.Error(), "mecatui --profile work login remote.example:443") {
		t.Fatalf("saved connection error = %v, want profile-aware login hint", err)
	}
	if got := ops.loginCommand("ADDRESS"); got != "mecatui --profile work login ADDRESS" {
		t.Fatalf("loginCommand = %q, want profile-aware login hint", got)
	}
	err := ops.login(t.Context(), clientauth.Connection{}, true)
	var authErr *client.AuthError
	if !errors.As(err, &authErr) || authErr.Reason != client.AuthStorageUnavailable {
		t.Fatalf("reauthentication error = %v, want storage unavailable", err)
	}
	if opened {
		t.Fatal("OIDC runtime opened despite missing saved credential state")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reauthentication created the profile clientauth root: %v", err)
	}
}

func TestRestartTargetSwitchDropsPriorTransportAndResume(t *testing.T) {
	var gotArgv []string
	var gotOptions runOptions
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: "other.example:443", Action: ui.ConnectSaved, ResumeSessionID: "must-drop"}, restartTransport{Target: "old.example:443", TLSCAFile: "/old-server-ca.pem"}, connectRestartOps{
		run: func(argv []string, options runOptions) error {
			gotArgv = append([]string(nil), argv...)
			gotOptions = options
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"mecatui", "connect", "other.example:443", "--tls"}
	if !slices.Equal(gotArgv, wantArgv) || gotOptions.connectResumeSessionID != "" {
		t.Fatalf("target-switch argv=%q resume=%q", gotArgv, gotOptions.connectResumeSessionID)
	}
}

func TestCrossTargetRecoveryActionsDowngradeToFreshSavedConnect(t *testing.T) {
	for _, action := range []ui.ConnectAction{ui.RetryAfterCleanup, ui.Reauthenticate} {
		t.Run(string(rune('0'+action)), func(t *testing.T) {
			var gotArgv []string
			var gotOptions runOptions
			lookups, logins := 0, 0
			err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: "other.example:443", Action: action, ResumeSessionID: "must-drop"}, restartTransport{Target: "original.example:443", TLSCAFile: "/original-ca.pem"}, connectRestartOps{
				run: func(argv []string, options runOptions) error {
					gotArgv, gotOptions = append([]string(nil), argv...), options
					return nil
				},
				connection: func(string) (clientauth.Connection, error) { lookups++; return clientauth.Connection{}, nil },
				login:      func(context.Context, clientauth.Connection, bool) error { logins++; return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"mecatui", "connect", "other.example:443", "--tls"}
			if !slices.Equal(gotArgv, want) || gotOptions.connectResumeSessionID != "" || lookups != 0 || logins != 0 {
				t.Fatalf("action %d: argv=%q options=%#v lookups=%d logins=%d", action, gotArgv, gotOptions, lookups, logins)
			}
		})
	}
}

type anonymousConnectServer struct {
	mecatlv1.UnimplementedHarnessServiceServer
}

func (anonymousConnectServer) GetCompatibilityInfo(context.Context, *mecatlv1.GetCompatibilityInfoRequest) (*mecatlv1.GetCompatibilityInfoResponse, error) {
	return &mecatlv1.GetCompatibilityInfoResponse{
		ApiMajor:     2,
		Capabilities: &mecatlv1.ServerCapabilities{},
	}, nil
}

func (anonymousConnectServer) CreateSession(context.Context, *mecatlv1.CreateSessionRequest) (*mecatlv1.CreateSessionResponse, error) {
	return &mecatlv1.CreateSessionResponse{SessionId: "anonymous-local"}, nil
}

func TestUnenrolledLocalTargetConnectsAnonymouslyWithoutCreatingAuthState(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(grpcServer, anonymousConnectServer{})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	target, dial, cleanup, err := resolveTransport(t.Context(), config{
		transportMode:  modeConnect,
		connectAddress: listener.Addr().String(),
	})
	defer cleanup()
	if err != nil || target != listener.Addr().String() || dial.AuthToken != "" || dial.TokenSource != nil {
		t.Fatalf("resolve = target %q dial %#v err %v, want credential-free local dial", target, dial, err)
	}
	if _, statErr := os.Stat(filepath.Join(xdg.ConfigHome, "mecatl")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("auth registry root was touched or created: %v", statErr)
	}

	cl, err := client.NewClient(dial)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	id, _, _, err := cl.CreateSession(t.Context(), mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, client.ModelSelection{})
	if err != nil || id != "anonymous-local" {
		t.Fatalf("anonymous CreateSession = %q, %v", id, err)
	}
}

func TestUnenrolledRemoteTargetReachesCredentialFreeServer(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	mecatlv1.RegisterHarnessServiceServer(grpcServer, anonymousConnectServer{})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	if client.IsLocalTarget(listener.Addr().String()) {
		t.Fatalf("test target %q unexpectedly classified local", listener.Addr())
	}
	invocation := resolveInvocation([]string{"mecatui", "connect", listener.Addr().String(), "--tls=false"})
	cfg, err := parseRunConfig(invocation)
	if err != nil {
		t.Fatal(err)
	}
	target, dial, cleanup, err := resolveTransport(t.Context(), cfg)
	defer cleanup()
	if err != nil || target != listener.Addr().String() || !dial.RemotePlaintextAllowed || dial.AuthToken != "" || dial.TokenSource != nil {
		t.Fatalf("resolve = target %q dial %#v err %v, want credential-free remote dial", target, dial, err)
	}
	cl, err := client.NewClient(dial)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	id, _, _, err := cl.CreateSession(t.Context(), mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, client.ModelSelection{})
	if err != nil || id != "anonymous-local" {
		t.Fatalf("credential-free CreateSession = %q, %v", id, err)
	}
}

func TestUnenrolledRemoteUnauthenticatedOffersServerAuthoritativeRecovery(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, status.Error(codes.Unauthenticated, "missing bearer")
	}))
	mecatlv1.RegisterHarnessServiceServer(grpcServer, anonymousConnectServer{})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	_, dial, cleanup, err := resolveTransport(t.Context(), config{
		transportMode:  modeConnect,
		connectAddress: listener.Addr().String(),
		tlsExplicit:    true,
	})
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	cl, err := client.NewClient(dial)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	_, _, _, err = cl.CreateSession(t.Context(), mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, client.ModelSelection{})
	reason, ok := client.AuthFailure(err, false)
	for _, want := range []string{"server requires caller authentication", "--auth-token", "if this server supports OIDC enrollment", "mecatui login " + listener.Addr().String()} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("CreateSession error missing %q: %v", want, err)
		}
	}
	if !ok || reason != client.AuthNotEnrolled || strings.Contains(err.Error(), "no saved credential") {
		t.Fatalf("CreateSession error=%v reason=%q ok=%v, want server-authoritative auth recovery", err, reason, ok)
	}
}

func TestUnenrolledLocalTargetMatrixResolvesAnonymous(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	for _, target := range []string{"localhost:8080", "127.0.0.1:8080", "[::1]:8080", "unix:///run/user/1000/mecated.sock"} {
		t.Run(target, func(t *testing.T) {
			got, dial, cleanup, err := resolveTransport(t.Context(), config{transportMode: modeConnect, connectAddress: target})
			defer cleanup()
			if err != nil || got != target || dial.Server != target || dial.AuthToken != "" || dial.TokenSource != nil {
				t.Fatalf("resolve = target %q dial %#v err %v, want anonymous local", got, dial, err)
			}
		})
	}
}

func TestRemoteAnonymousProductionPathResolvesTLSAndPlaintext(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })
	t.Setenv("MECATL_AUTH_TOKEN", "")
	root := filepath.Join(xdg.ConfigHome, "mecatl")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "clientauth-connections.json"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                    string
		argv                    []string
		wantTLS                 bool
		wantPlaintextAuthorized bool
	}{
		{
			name:    "remote defaults to verified TLS",
			argv:    []string{"mecatui", "connect", "remote.example:443", "--anonymous"},
			wantTLS: true,
		},
		{
			name:                    "explicit TLS false authorizes credential-free plaintext",
			argv:                    []string{"mecatui", "connect", "remote.example:9080", "--anonymous", "--tls=false"},
			wantPlaintextAuthorized: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := resolveInvocation(tc.argv)
			if invocation.err != nil {
				t.Fatalf("resolveInvocation: %v", invocation.err)
			}
			cfg, err := parseRunConfig(invocation)
			if err != nil {
				t.Fatalf("parseRunConfig: %v", err)
			}
			if !cfg.anonymous {
				t.Fatal("production parse path did not retain --anonymous")
			}
			target, dial, cleanup, err := resolveTransport(t.Context(), cfg)
			defer cleanup()
			if err != nil || target != cfg.connectAddress || dial.UseTLS != tc.wantTLS || dial.RemotePlaintextAllowed != tc.wantPlaintextAuthorized || dial.AuthToken != "" || dial.TokenSource != nil || !dial.ExplicitAnonymous {
				t.Fatalf("target=%q dial=%#v err=%v", target, dial, err)
			}
		})
	}
}

func TestCredentialIndependentModesIgnoreSavedEnrollmentLookupFailures(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })
	root := filepath.Join(xdg.ConfigHome, "mecatl")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "clientauth-connections.json"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		authToken string
		anonymous bool
	}{
		{name: "static bearer", authToken: "explicit-token"},
		{name: "anonymous", anonymous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, dial, cleanup, err := resolveTransport(t.Context(), config{
				transportMode:  modeConnect,
				connectAddress: "remote.example:443",
				authToken:      tc.authToken,
				anonymous:      tc.anonymous,
				useTLS:         true,
			})
			defer cleanup()
			if err != nil || target != "remote.example:443" || dial.AuthToken != tc.authToken || dial.TokenSource != nil || dial.ExplicitAnonymous != tc.anonymous {
				t.Fatalf("target=%q dial=%#v err=%v, want credential-independent mode despite corrupt registry", target, dial, err)
			}
		})
	}
}

func TestMalformedOrUnreadableRegistryFailsClosedForAllTargets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
	}{
		{name: "malformed", setup: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable shape", setup: func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldConfigHome := xdg.ConfigHome
			xdg.ConfigHome = t.TempDir()
			t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })
			root := filepath.Join(xdg.ConfigHome, "mecatl")
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, filepath.Join(root, "clientauth-connections.json"))

			for _, target := range []string{"127.0.0.1:8080", "remote.example:443"} {
				_, dial, cleanup, err := resolveTransport(t.Context(), config{transportMode: modeConnect, connectAddress: target, useTLS: true})
				cleanup()
				reason, ok := client.AuthFailure(err, false)
				if dial.Server != "" || !ok || reason != client.AuthStorageUnavailable {
					t.Fatalf("target=%q dial=%#v err=%v reason=%q ok=%v, want fail-closed storage error", target, dial, err, reason, ok)
				}
			}
		})
	}
}

func TestSavedLocalEnrollmentIsNotIgnored(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })
	registry, err := clientauth.OpenRegistry(filepath.Join(xdg.ConfigHome, "mecatl"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = registry.Upsert(clientauth.Connection{Identity: clientauth.Identity{
		Target: "127.0.0.1:8080", Issuer: "https://issuer.example", ClientID: "client",
		Audience: "audience", RedirectURI: "http://127.0.0.1:18473/oauth/callback", Scopes: []string{"openid"},
	}})
	if err != nil {
		t.Fatal(err)
	}

	_, dial, cleanup, resolveErr := resolveTransport(t.Context(), config{transportMode: modeConnect, connectAddress: "127.0.0.1:8080"})
	defer cleanup()
	reason, ok := client.AuthFailure(resolveErr, false)
	if dial.Server != "" || !ok || reason != client.AuthStorageUnavailable {
		t.Fatalf("dial=%#v err=%v reason=%q ok=%v, want saved-enrollment credential path", dial, resolveErr, reason, ok)
	}
}

func TestResolveTransportUsesPersistedServerCAWithExplicitOverride(t *testing.T) {
	keyring.MockInit()
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	issuer := newOIDCTestIssuer(t, "transport-test", nil)

	root := filepath.Join(xdg.ConfigHome, "mecatl")
	issuerCA := filepath.Join(root, "issuer-ca.pem")
	serverCA := filepath.Join(root, "server-ca.pem")
	explicitCA := filepath.Join(root, "explicit-ca.pem")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	issuer.writeCA(t, issuerCA)
	id := clientauth.Identity{
		Target: "saved.example:443", Issuer: issuer.Server.URL, ClientID: "client", Audience: "audience",
		RedirectURI: "http://127.0.0.1:18473/oauth/callback", Scopes: []string{"openid"},
	}
	registry, err := clientauth.OpenRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Upsert(clientauth.Connection{Identity: id, IssuerCAFile: issuerCA, ServerCAFile: serverCA, IssuerAddressPolicy: clientauth.IssuerAddressPolicyPrivate}); err != nil {
		t.Fatal(err)
	}
	keys, err := clientauth.NewKeyringProvider(root)
	if err != nil {
		t.Fatal(err)
	}
	store, err := clientauth.OpenStore(t.Context(), root, keys)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := clientauth.NewCredentials(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.Save(t.Context(), id, clientauth.Token{AccessToken: "saved-token", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour).Format(time.RFC3339)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name            string
		ca              string
		authToken       string
		anonymous       bool
		tlsExplicit     bool
		useTLS          bool
		insecure        bool
		want            string
		wantTokenSource bool
		wantPlaintext   bool
		wantInsecure    bool
	}{
		{name: "saved CA is the managed OIDC default", useTLS: true, want: serverCA, wantTokenSource: true},
		{name: "explicit connect CA overrides saved CA", ca: explicitCA, useTLS: true, want: explicitCA, wantTokenSource: true},
		{name: "saved CA is independent of static bearer selection", authToken: "static-token", useTLS: true, want: serverCA},
		{name: "static bearer insecure mode remains caller-controlled", authToken: "static-token", useTLS: true, insecure: true, want: serverCA, wantInsecure: true},
		{name: "static bearer plaintext remains caller-controlled", authToken: "static-token", tlsExplicit: true, want: serverCA, wantPlaintext: true},
		{name: "explicit connect CA overrides saved CA with static bearer", ca: explicitCA, authToken: "static-token", useTLS: true, want: explicitCA},
		{name: "saved CA is independent of anonymous selection", anonymous: true, useTLS: true, want: serverCA},
		{name: "anonymous insecure mode remains caller-controlled", anonymous: true, useTLS: true, insecure: true, want: serverCA, wantInsecure: true},
		{name: "anonymous plaintext remains caller-controlled", anonymous: true, tlsExplicit: true, want: serverCA, wantPlaintext: true},
		{name: "explicit connect CA overrides saved CA with anonymous", ca: explicitCA, anonymous: true, useTLS: true, want: explicitCA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, dial, cleanup, err := resolveTransport(t.Context(), config{
				transportMode: modeConnect, connectAddress: id.Target, tlsCA: tc.ca,
				authToken: tc.authToken, anonymous: tc.anonymous,
				tlsExplicit: tc.tlsExplicit, useTLS: tc.useTLS, insecure: tc.insecure,
			})
			defer cleanup()
			if err != nil || target != id.Target || dial.Server != id.Target || dial.UseTLS != tc.useTLS || dial.Insecure != tc.wantInsecure || dial.RemotePlaintextAllowed != tc.wantPlaintext || dial.TLSCAFile != tc.want || (dial.TokenSource != nil) != tc.wantTokenSource || dial.AuthToken != tc.authToken || dial.ExplicitAnonymous != tc.anonymous {
				t.Fatalf("target=%q dial=%#v err=%v, want saved verified transport with CA %q", target, dial, err, tc.want)
			}
		})
	}
}

func TestExplicitConnectReusesSavedServerCAOnlyForSameDialTarget(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	root := filepath.Join(xdg.ConfigHome, "mecatl")
	registry, err := clientauth.OpenRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	id := clientauth.Identity{
		Target: "MiXeD.Example:0443", Issuer: "https://issuer.example", ClientID: "client", Audience: "audience",
		RedirectURI: "http://127.0.0.1:18473/oauth/callback", Scopes: []string{"openid"},
	}
	const savedCA = "/saved-server-ca.pem"
	if _, err := registry.Upsert(clientauth.Connection{
		Identity: id, ResourceURL: "https://resource.example", ServerCAFile: savedCA,
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, address, explicitCA, wantCA string
		authToken                         string
		anonymous                         bool
	}{
		{name: "bearer canonical target", address: "MIXED.EXAMPLE:00443", authToken: "token", wantCA: savedCA},
		{name: "anonymous bare target defaults to HTTPS port", address: "mixed.example", anonymous: true, wantCA: savedCA},
		{name: "bearer explicit CA wins", address: "mixed.example:443", authToken: "token", explicitCA: "/explicit-server-ca.pem", wantCA: "/explicit-server-ca.pem"},
		{name: "anonymous resource alias does not retarget trust", address: "https://resource.example", anonymous: true},
		{name: "bearer resource hostname alias does not retarget trust", address: "resource.example", authToken: "token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, dial, cleanup, err := resolveTransport(t.Context(), config{
				transportMode: modeConnect, connectAddress: tc.address, useTLS: true, tlsCA: tc.explicitCA,
				authToken: tc.authToken, anonymous: tc.anonymous,
			})
			defer cleanup()
			if err != nil || target != tc.address || dial.Server != tc.address || dial.TLSCAFile != tc.wantCA || dial.AuthToken != tc.authToken || dial.ExplicitAnonymous != tc.anonymous || dial.TokenSource != nil {
				t.Fatalf("target=%q dial=%#v err=%v, want direct explicit dial with CA %q", target, dial, err, tc.wantCA)
			}
		})
	}

	ipv6ID := id
	ipv6ID.Target = "[::1]:443"
	if _, err := registry.Upsert(clientauth.Connection{Identity: ipv6ID, ResourceURL: "https://ipv6-resource.example", ServerCAFile: savedCA}); err != nil {
		t.Fatal(err)
	}
	ipv6ZoneID := ipv6ID
	ipv6ZoneID.Target = "[fe80::1%en0]:443"
	if _, err := registry.Upsert(clientauth.Connection{Identity: ipv6ZoneID, ResourceURL: "https://ipv6-zone-resource.example", ServerCAFile: savedCA}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, address string
		authToken     string
		anonymous     bool
	}{
		{name: "bearer bracketed IPv6 defaults to HTTPS port", address: "[::1]", authToken: "token"},
		{name: "anonymous expanded IPv6 canonical target", address: "[0:0:0:0:0:0:0:1]:00443", anonymous: true},
		{name: "bearer bracketed IPv6 zone defaults to HTTPS port", address: "[fe80::1%EN0]", authToken: "token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, dial, cleanup, err := resolveTransport(t.Context(), config{
				transportMode: modeConnect, connectAddress: tc.address, useTLS: true,
				authToken: tc.authToken, anonymous: tc.anonymous,
			})
			defer cleanup()
			if err != nil || target != tc.address || dial.Server != tc.address || dial.TLSCAFile != savedCA || dial.AuthToken != tc.authToken || dial.ExplicitAnonymous != tc.anonymous || dial.TokenSource != nil {
				t.Fatalf("target=%q dial=%#v err=%v, want direct explicit IPv6 dial with saved CA %q", target, dial, err, savedCA)
			}
		})
	}
}

func TestConnectUsesSavedServerCAForLazyTLSRPC(t *testing.T) {
	t.Setenv("MECATL_AUTH_TOKEN", "")
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	issuer := newOIDCTestIssuer(t, "saved-server-ca", nil)
	root := filepath.Join(xdg.ConfigHome, "mecatl")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	issuerCA := filepath.Join(root, "issuer-ca.pem")
	issuer.writeCA(t, issuerCA)

	// The macOS platform verifier rejects Ed25519 before reporting an unknown authority.
	caPrivate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "server-root"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(
		rand.Reader, caTemplate, caTemplate, caPrivate.Public(), caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	leafPrivate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "mecated"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(
		rand.Reader, leafTemplate, caTemplate, leafPrivate.Public(), caPrivate)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafPrivate)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafKeyDER}))
	if err != nil {
		t.Fatal(err)
	}
	serverCA := filepath.Join(root, "server-ca.pem")
	if err := os.WriteFile(serverCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	wrongCA := issuerCA // The issuer and gRPC server deliberately have distinct roots.

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12})))
	mecatlv1.RegisterHarnessServiceServer(grpcServer, anonymousConnectServer{})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	address := listener.Addr().String()
	id := clientauth.Identity{Target: address, Issuer: issuer.Server.URL, ClientID: "client", Audience: "audience", RedirectURI: "http://127.0.0.1:18473/oauth/callback", Scopes: []string{"openid"}}
	if _, err := clientauth.ResolveCredentialStore(t.Context(), root, credentialbackend.ModeFile); err != nil {
		t.Fatal(err)
	}
	store, err := clientauth.OpenCredentialStore(t.Context(), root, credentialbackend.BackendFile)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := clientauth.NewCredentials(store)
	if err != nil {
		t.Fatal(err)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer.Server.URL, "sub": "fixture-user", "aud": "audience",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Add(-time.Minute).Unix(),
	})
	token.Header["kid"] = "saved-server-ca"
	accessToken, err := token.SignedString(issuer.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.Save(t.Context(), id, clientauth.Token{AccessToken: accessToken, TokenType: "Bearer", Expiry: time.Now().Add(time.Hour).Format(time.RFC3339)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, savedCA   string
		args            []string
		managed, wantOK bool
	}{
		{name: "managed saved CA without TLS flag", savedCA: serverCA, managed: true, wantOK: true},
		{name: "managed explicit CA overrides wrong saved CA", savedCA: wrongCA, args: []string{"--tls-ca", serverCA}, managed: true, wantOK: true},
		{name: "managed wrong explicit CA overrides correct saved CA", savedCA: serverCA, args: []string{"--tls-ca", wrongCA}, managed: true},
		{name: "managed missing saved CA is rejected", managed: true},
		{name: "managed wrong saved CA is rejected", savedCA: wrongCA, managed: true},
		{name: "anonymous saved CA", savedCA: serverCA, args: []string{"--anonymous", "--tls"}, wantOK: true},
		{name: "bearer saved CA", savedCA: serverCA, args: []string{"--auth-token", "token", "--tls"}, wantOK: true},
		{name: "wrong explicit CA overrides correct saved CA", savedCA: serverCA, args: []string{"--anonymous", "--tls", "--tls-ca", wrongCA}},
		{name: "missing saved CA is rejected", args: []string{"--anonymous", "--tls"}},
		{name: "wrong saved CA is rejected", savedCA: wrongCA, args: []string{"--anonymous", "--tls"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry, err := clientauth.OpenRegistry(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := registry.Upsert(clientauth.Connection{Identity: id, IssuerCAFile: issuerCA, ServerCAFile: tc.savedCA}); err != nil {
				t.Fatal(err)
			}
			invocation := resolveInvocation(append([]string{"mecatui", "connect", address}, tc.args...))
			if invocation.err != nil {
				t.Fatal(invocation.err)
			}
			cfg, err := parseRunConfig(invocation)
			if err != nil {
				t.Fatal(err)
			}
			_, dial, cleanup, err := resolveTransport(t.Context(), cfg)
			defer cleanup()
			if err != nil || !dial.UseTLS || (dial.TokenSource != nil) != tc.managed {
				t.Fatalf("resolve dial=%#v err=%v, want parsed TLS dial managed=%v", dial, err, tc.managed)
			}
			cl, err := client.NewClient(dial)
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got, _, _, callErr := cl.CreateSession(ctx, mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, client.ModelSelection{})
			if tc.wantOK {
				if callErr != nil || got != "anonymous-local" {
					t.Fatalf("lazy TLS CreateSession = %q, %v", got, callErr)
				}
				return
			}
			want := "x509: certificate signed by unknown authority"
			if tc.savedCA == "" && runtime.GOOS == "darwin" {
				want = "certificate is not trusted" // macOS platform verifier wording
			}
			if callErr == nil || !strings.Contains(callErr.Error(), want) {
				t.Fatalf("CreateSession = %v, want %q certificate failure", callErr, want)
			}
		})
	}
}

func TestUnenrolledRemoteTargetResolvesCredentialFreeWithVerifiedTLS(t *testing.T) {
	oldConfigHome := xdg.ConfigHome
	xdg.ConfigHome = t.TempDir()
	t.Cleanup(func() { xdg.ConfigHome = oldConfigHome })

	invocation := resolveInvocation([]string{"mecatui", "connect", "new.example:443"})
	if invocation.err != nil {
		t.Fatal(invocation.err)
	}
	cfg, err := parseRunConfig(invocation)
	if err != nil {
		t.Fatal(err)
	}
	target, dial, cleanup, err := resolveTransport(t.Context(), cfg)
	defer cleanup()
	if err != nil || target != "new.example:443" || dial.Server != target || !dial.UseTLS || dial.Insecure || dial.RemotePlaintextAllowed || dial.AuthToken != "" || dial.TokenSource != nil {
		t.Fatalf("target=%q dial=%#v err=%v, want credential-free verified-TLS dial", target, dial, err)
	}
}

func TestRestartConnectActionsAndBrowserBoundary(t *testing.T) {
	for _, action := range []ui.ConnectAction{ui.ConnectSaved, ui.RetryAfterCleanup, ui.Reauthenticate, ui.AddTarget} {
		t.Run(string(rune('0'+action)), func(t *testing.T) {
			var runs, logins, lookups int
			var lastArgv []string
			var loginIssuerCA string
			var lastOptions runOptions
			ops := connectRestartOps{
				run: func(argv []string, options runOptions) error {
					runs++
					lastArgv = append([]string(nil), argv...)
					lastOptions = options
					return nil
				},
				connection: func(target string) (clientauth.Connection, error) {
					lookups++
					return clientauth.Connection{Identity: clientauth.Identity{Target: target}, IssuerCAFile: "/issuer-ca-a.pem"}, nil
				},
				login: func(_ context.Context, conn clientauth.Connection, _ bool) error {
					logins++
					loginIssuerCA = conn.IssuerCAFile
					return nil
				},
				loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
					return context.WithCancel(context.Background())
				},
			}
			err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: "canonical.example:443", Action: action, ResumeSessionID: "session-1"}, restartTransport{Target: "canonical.example:443", TLSCAFile: "/server-ca-b.pem"}, ops)
			if err != nil {
				t.Fatal(err)
			}
			wantLogin := 0
			if action == ui.Reauthenticate {
				wantLogin = 1
			}
			if logins != wantLogin || lookups != wantLogin {
				t.Fatalf("action %d: lookups=%d logins=%d, want %d", action, lookups, logins, wantLogin)
			}
			if action == ui.Reauthenticate && loginIssuerCA != "/issuer-ca-a.pem" {
				t.Fatalf("reauth issuer CA path = %q, want CA A", loginIssuerCA)
			}
			if runs != 1 {
				t.Fatalf("action %d: runs=%d, want 1", action, runs)
			}
			if action != ui.AddTarget {
				wantArgv := []string{"mecatui", "connect", "canonical.example:443", "--tls", "--tls-ca", "/server-ca-b.pem"}
				if !slices.Equal(lastArgv, wantArgv) {
					t.Fatalf("action %d: argv=%q, want %q", action, lastArgv, wantArgv)
				}
			}
			wantResume := action == ui.Reauthenticate || action == ui.RetryAfterCleanup
			if (lastOptions.connectResumeSessionID != "") != wantResume {
				t.Fatalf("action %d: resume=%q, want present=%v", action, lastOptions.connectResumeSessionID, wantResume)
			}
		})
	}
}

// TestReauthenticateRestartAlwaysPassesNoBrowser pins that
// restartFromConnectIntentWith's Reauthenticate branch passes true to the
// login call unconditionally (the recovery overlay never opens a
// browser). ConnectRestartIntent carries no NoBrowser field, so there is no
// producer-supplied value that could reopen the browser path here.
func TestReauthenticateRestartAlwaysPassesNoBrowser(t *testing.T) {
	var gotNoBrowser bool
	var logins int
	ops := connectRestartOps{
		run: func([]string, runOptions) error { return nil },
		connection: func(target string) (clientauth.Connection, error) {
			return clientauth.Connection{Identity: clientauth.Identity{Target: target}}, nil
		},
		login: func(_ context.Context, _ clientauth.Connection, headless bool) error {
			logins++
			gotNoBrowser = headless
			return nil
		},
		loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
	}
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: "canonical.example:443", Action: ui.Reauthenticate}, restartTransport{Target: "canonical.example:443"}, ops)
	if err != nil {
		t.Fatal(err)
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1", logins)
	}
	if !gotNoBrowser {
		t.Fatal("login noBrowser = false, want true")
	}
}

func TestRecoveryRestartFailureClearsStaleAuthRecovery(t *testing.T) {
	const target = "canonical.example:443"
	for _, action := range []ui.ConnectAction{ui.RetryAfterCleanup, ui.Reauthenticate} {
		t.Run(string(rune('0'+action)), func(t *testing.T) {
			var reopened runOptions
			runs := 0
			err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: target, Action: action, ResumeSessionID: "session-1"}, restartTransport{Target: target, TLSCAFile: "/server-ca.pem"}, connectRestartOps{
				run: func(argv []string, options runOptions) error {
					runs++
					if len(argv) > 1 {
						return errors.New("injected connect failure")
					}
					reopened = options
					return nil
				},
				connection: func(string) (clientauth.Connection, error) {
					return clientauth.Connection{Identity: clientauth.Identity{Target: target}}, nil
				},
				login: func(context.Context, clientauth.Connection, bool) error { return nil },
				loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
					return context.WithCancel(t.Context())
				},
			})
			if err != nil || runs != 2 {
				t.Fatalf("restart = %v, runs=%d", err, runs)
			}
			if reopened.connectReason != "" || reopened.connectResumeSessionID != "session-1" || reopened.connectTransport.Target != target || reopened.connectTransport.TLSCAFile != "/server-ca.pem" {
				t.Fatalf("reopened recovery options = %#v", reopened)
			}

			m := ui.New(ui.Deps{Connect: staticConnectController{target: target}, ConnectOpen: true, ConnectReason: reopened.connectReason, ConnectTarget: reopened.connectTarget, ConnectResumeSessionID: reopened.connectResumeSessionID, Theme: theme.New("aztec", theme.AztecPalette()), Ctx: t.Context(), NoAltScreen: true})
			model, _ := m.Update(m.Init()())
			m = model.(ui.Model)
			model, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
			m = model.(ui.Model)
			model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = model.(ui.Model)
			model, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			intent, ok := model.(ui.Model).ConnectRestartIntent()
			if !ok || intent.Action != ui.ConnectSaved || intent.Target != target || intent.ResumeSessionID != "" {
				t.Fatalf("second-attempt intent = %#v, ok=%v", intent, ok)
			}
		})
	}
}

func TestReauthenticationFailurePreservesRecoveryState(t *testing.T) {
	const target = "canonical.example:443"
	var reopened runOptions
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: target, Action: ui.Reauthenticate, ResumeSessionID: "session-1"}, restartTransport{Target: target, TLSCAFile: "/server-ca.pem"}, connectRestartOps{
		run: func(_ []string, options runOptions) error { reopened = options; return nil },
		connection: func(string) (clientauth.Connection, error) {
			return clientauth.Connection{}, errors.New("injected saved connection failure")
		},
		loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
			return context.WithCancel(t.Context())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.connectReason != client.AuthSessionExpired || reopened.connectTarget != target || reopened.connectResumeSessionID != "session-1" || reopened.connectTransport.Target != target || reopened.connectTransport.TLSCAFile != "/server-ca.pem" {
		t.Fatalf("reopened reauthentication options = %#v", reopened)
	}
}

func TestRestartConnectRejectsUnknownAction(t *testing.T) {
	called := false
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{}, restartTransport{}, connectRestartOps{run: func([]string, runOptions) error { called = true; return nil }})
	if err == nil || !strings.Contains(err.Error(), "invalid connect action") || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}

func TestConnectRestartCompatibilityFailureReopensSafeRecovery(t *testing.T) {
	compatibilityErr := startupCompatibilityCheck(t, 3)
	invalidErr := startupCompatibilityCheck(t, 0)
	for _, tc := range []struct {
		name     string
		err      error
		want     string
		noRemote string
	}{
		{name: "update advice", err: &startupCompatibilityError{cause: compatibilityErr}, want: "update mecatui"},
		{name: "invalid descriptor", err: &startupCompatibilityError{cause: invalidErr}, want: "invalid compatibility information"},
		{name: "probe timeout", err: &startupCompatibilityError{cause: context.DeadlineExceeded}, want: "compatibility check timed out"},
		{name: "remote text is redacted", err: &startupCompatibilityError{cause: errors.New("arbitrary remote-private-detail")}, want: "compatibility check failed", noRemote: "arbitrary remote-private-detail"},
	} {
		for _, action := range []ui.ConnectAction{ui.RetryAfterCleanup, ui.Reauthenticate} {
			t.Run(tc.name+string(rune('0'+action)), func(t *testing.T) {
				const target = "canonical.example:443"
				var recovery runOptions
				runs, logins := 0, 0
				err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: target, Action: action, ResumeSessionID: "session-1"}, restartTransport{Target: target, TLSCAFile: "/server-ca.pem"}, connectRestartOps{
					run: func(argv []string, options runOptions) error {
						runs++
						if len(argv) > 1 {
							return tc.err
						}
						recovery = options
						return nil
					},
					connection: func(string) (clientauth.Connection, error) {
						return clientauth.Connection{Identity: clientauth.Identity{Target: target}}, nil
					},
					login: func(context.Context, clientauth.Connection, bool) error { logins++; return nil },
					loginContext: func(time.Duration) (context.Context, context.CancelFunc) {
						return context.WithCancel(t.Context())
					},
				})
				if err != nil || runs != 2 {
					t.Fatalf("restart = %v, runs = %d", err, runs)
				}
				wantLogins := 0
				if action == ui.Reauthenticate {
					wantLogins = 1
				}
				if logins != wantLogins || recovery.connectReason != "" || recovery.connectError == "" || !strings.Contains(recovery.connectError, tc.want) || (tc.noRemote != "" && strings.Contains(recovery.connectError, tc.noRemote)) {
					t.Fatalf("logins=%d recovery=%#v", logins, recovery)
				}
				model := ui.New(ui.Deps{Connect: staticConnectController{target: target}, ConnectOpen: true, ConnectError: recovery.connectError, ConnectReason: recovery.connectReason, ConnectTarget: recovery.connectTarget, ConnectResumeSessionID: recovery.connectResumeSessionID, Theme: theme.New("aztec", theme.AztecPalette()), Ctx: t.Context(), NoAltScreen: true})
				updated, _ := model.Update(model.Init()())
				updated, _ = updated.(ui.Model).Update(tea.WindowSizeMsg{Width: 160, Height: 48})
				view := updated.(ui.Model).View().Content
				if !strings.Contains(view, tc.want) || (tc.noRemote != "" && strings.Contains(view, tc.noRemote)) || strings.Contains(view, "Authentication needs attention.") {
					t.Fatalf("recovery UI = %q", view)
				}
			})
		}
	}
}

func TestConnectRestartAuthenticationFailurePreservesRecovery(t *testing.T) {
	const target = "canonical.example:443"
	var recovery runOptions
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: target, Action: ui.RetryAfterCleanup, ResumeSessionID: "session-1"}, restartTransport{Target: target}, connectRestartOps{
		run: func(argv []string, options runOptions) error {
			if len(argv) > 1 {
				return &client.AuthError{Reason: client.AuthRejected}
			}
			recovery = options
			return nil
		},
	})
	if err != nil || recovery.connectReason != client.AuthRejected {
		t.Fatalf("restart = %v, recovery = %#v", err, recovery)
	}
}

func TestConnectRestartCancellationDoesNotReopenRecovery(t *testing.T) {
	runs := 0
	err := restartFromConnectIntentWith([]string{"mecatui"}, ui.ConnectRestartIntent{Target: "canonical.example:443", Action: ui.RetryAfterCleanup}, restartTransport{Target: "canonical.example:443"}, connectRestartOps{
		run: func([]string, runOptions) error { runs++; return context.Canceled },
	})
	if !errors.Is(err, context.Canceled) || runs != 1 {
		t.Fatalf("restart = %v, runs = %d", err, runs)
	}
}

func startupCompatibilityCheck(t *testing.T, major int32) error {
	t.Helper()
	target := startStartupCompatibilityServer(t, &startupCompatibilityServer{major: major})
	cl, err := client.NewClient(client.DialConfig{Server: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl.CheckCompatibility(t.Context())
}

func TestSavedLoginContextRespondsToTerminationSignals(t *testing.T) {
	for _, delivered := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(delivered.String(), func(t *testing.T) {
			signalCh := make(chan os.Signal, 1)
			var subscribed []os.Signal
			ctx, cancel := newSavedLoginContextWithNotifier(time.Minute, func(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
				subscribed = append([]os.Signal(nil), signals...)
				child, stop := context.WithCancel(parent)
				go func() {
					select {
					case sig := <-signalCh:
						if slices.Contains(signals, sig) {
							stop()
						}
					case <-child.Done():
					}
				}()
				return child, stop
			})
			defer cancel()
			if !slices.Contains(subscribed, delivered) {
				t.Fatalf("notifier signals = %v, missing %v", subscribed, delivered)
			}
			signalCh <- delivered
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatalf("context did not respond to %v", delivered)
			}
		})
	}
}

func TestSavedLoginContextIsBoundedAndCancelable(t *testing.T) {
	ctx, cancel := newSavedLoginContext(2 * time.Second)
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 2*time.Second {
		cancel()
		t.Fatalf("deadline = %v, ok=%v", deadline, ok)
	}
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("cancel did not stop login context")
	}
}
