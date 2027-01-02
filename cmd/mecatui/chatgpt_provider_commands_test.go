package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
	"github.com/stacklok/mecatl/internal/adapter/credentialstore"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

const chatGPTFileNotice = "owner-only plaintext file, readable by same-UID processes"

type launcherFunc func(context.Context, string) error

func (f launcherFunc) Open(ctx context.Context, url string) error { return f(ctx, url) }

// wireChatGPTHarness routes the ChatGPT seams through h while keeping every
// option runChatGPTCredential chose. launcher, when set, replaces h's browser;
// seen, when set, receives the options the command passed.
func wireChatGPTHarness(h *chatgpttest.Harness, commands *providerCommands, launcher oauthlogin.BrowserLauncher, seen *chatgpt.LoginOptions) {
	commands.backend.chatGPTInspect = chatgpt.InspectStatus
	commands.backend.chatGPTLogin = func(ctx context.Context, opts chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
		if seen != nil {
			*seen = opts
		}
		o := h.LoginOptions()
		o.Root, o.NoBrowser, o.URLWriter, o.CallbackPort, o.OnBackendSelected = opts.Root, opts.NoBrowser, opts.URLWriter, opts.CallbackPort, opts.OnBackendSelected
		// Auto would probe Secret Service over D-Bus; the harness keyring stands in.
		if opts.CredentialStoreMode != credentialbackend.ModeAuto {
			o.CredentialStoreMode = opts.CredentialStoreMode
		}
		if opts.NoBrowser {
			o.URLWriter = h.NoBrowserWriter(opts.URLWriter)
		}
		if launcher != nil {
			o.Launcher = launcher
		}
		return chatgpt.Login(ctx, o)
	}
	commands.backend.chatGPTLogout = func(ctx context.Context, opts chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
		o := h.LogoutOptions()
		o.Root = opts.Root
		return chatgpt.Logout(ctx, o)
	}
}

// chatGPTRoute resolves argv as main does and builds the selected profile's
// provider commands with ChatGPT wired to a fresh harness.
func chatGPTRoute(t *testing.T, argv ...string) (invocationResolution, providerCommands, profilePaths, *chatgpttest.Harness) {
	t.Helper()
	res := resolveInvocation(append([]string{"mecatui"}, argv...))
	if res.err != nil {
		t.Fatalf("resolve %q: %v", argv, res.err)
	}
	paths := mustProfilePaths(t, res.profile)
	commands := newProviderCommands(paths)
	commands.backend.toolHiveAvailable = func() bool { return false }
	h := chatgpttest.New(t)
	h.Root = paths.ChatGPTRoot()
	wireChatGPTHarness(h, &commands, nil, nil)
	return res, commands, paths, h
}

func chatGPTState(t *testing.T, root string) chatgpt.Status {
	t.Helper()
	status, err := chatgpt.InspectStatus(root)
	if err != nil {
		t.Fatalf("InspectStatus(%s): %v", root, err)
	}
	return status
}

func TestProvidersLoginChatGPTResolution(t *testing.T) {
	type want struct {
		profile  string
		opts     providerLoginOptions
		provider string
	}
	auto := providerLoginOptions{credentialStore: "auto"}
	for _, tc := range []struct {
		name string
		argv []string
		want want
	}{
		{"defaults", []string{"providers", "login", "chatgpt"}, want{"", auto, "chatgpt"}},
		{"spaced values", []string{"providers", "login", "chatgpt", "--no-browser", "--callback-port", "8765", "--credential-store", "file"},
			want{"", providerLoginOptions{noBrowser: true, callbackPort: 8765, callbackPortSet: true, credentialStore: "file", credentialStoreSet: true}, "chatgpt"}},
		{"equals values", []string{"providers", "login", "chatgpt", "--callback-port=65535", "--credential-store=keyring"},
			want{"", providerLoginOptions{callbackPort: 65535, callbackPortSet: true, credentialStore: "keyring", credentialStoreSet: true}, "chatgpt"}},
		{"explicit defaults still recorded", []string{"providers", "login", "chatgpt", "--callback-port", "0", "--credential-store=auto"},
			want{"", providerLoginOptions{callbackPortSet: true, credentialStore: "auto", credentialStoreSet: true}, "chatgpt"}},
		{"before providers", []string{"--profile", "work", "providers", "login", "chatgpt"}, want{"work", auto, "chatgpt"}},
		{"before login", []string{"providers", "--profile", "work", "login", "chatgpt"}, want{"work", auto, "chatgpt"}},
		{"before provider", []string{"providers", "login", "--profile=work", "chatgpt"}, want{"work", auto, "chatgpt"}},
		{"trailing after flags", []string{"providers", "login", "chatgpt", "--credential-store=file", "--profile", "work"},
			want{"work", providerLoginOptions{credentialStore: "file", credentialStoreSet: true}, "chatgpt"}},
		{"trailing between flags", []string{"providers", "login", "chatgpt", "--no-browser", "--profile=work", "--callback-port=2000"},
			want{"work", providerLoginOptions{noBrowser: true, callbackPort: 2000, callbackPortSet: true, credentialStore: "auto"}, "chatgpt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := resolveInvocation(append([]string{"mecatui"}, tc.argv...))
			if res.err != nil {
				t.Fatalf("err = %v", res.err)
			}
			if res.mode != modeProviderCredential || res.providerAction != providerActionLogin || res.providerName != tc.want.provider || len(res.remaining) != 0 {
				t.Fatalf("resolution = %+v", res)
			}
			if res.profile.Profile != tc.want.profile || res.loginOpts != tc.want.opts {
				t.Fatalf("profile=%q opts=%+v, want %q %+v", res.profile.Profile, res.loginOpts, tc.want.profile, tc.want.opts)
			}
		})
	}

	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"store swallows selector", []string{"providers", "login", "chatgpt", "--credential-store", "--profile", "work"}, "--credential-store must be auto, keyring, or file"},
		{"negative port", []string{"providers", "login", "chatgpt", "--callback-port", "-1"}, "--callback-port must be 0 or between 1024 and 65535"},
		{"privileged port", []string{"providers", "login", "chatgpt", "--callback-port=80"}, "--callback-port must be 0 or between 1024 and 65535"},
		{"port too large", []string{"providers", "login", "chatgpt", "--callback-port", "70000"}, "--callback-port must be 0 or between 1024 and 65535"},
		{"port not a number", []string{"providers", "login", "chatgpt", "--callback-port", "abc"}, "invalid value"},
		{"bogus store", []string{"providers", "login", "chatgpt", "--credential-store=bogus"}, "--credential-store must be auto, keyring, or file"},
		{"empty store equals", []string{"providers", "login", "chatgpt", "--credential-store="}, "--credential-store must be auto, keyring, or file"},
		{"empty store arg", []string{"providers", "login", "chatgpt", "--credential-store", ""}, "--credential-store must be auto, keyring, or file"},
		{"extra operand", []string{"providers", "login", "chatgpt", "extra"}, `unexpected argument "extra"`},
		{"unknown flag", []string{"providers", "login", "chatgpt", "--skip-browser"}, "flag provided but not defined"},
		{"missing provider", []string{"providers", "login"}, "missing PROVIDER"},
		{"flag instead of provider", []string{"providers", "login", "--no-browser", "chatgpt"}, "missing PROVIDER"},
		{"selector repeated across login", []string{"providers", "--profile", "a", "login", "--profile", "b", "chatgpt"}, "--profile was specified more than once"},
		{"selector repeated leading and trailing", []string{"--profile", "a", "providers", "login", "chatgpt", "--profile", "b"}, "--profile was specified more than once"},
		{"selector repeated trailing", []string{"providers", "login", "chatgpt", "--profile", "a", "--profile=b"}, "--profile was specified more than once"},
		{"status selector repeated", []string{"providers", "--profile", "a", "status", "--profile", "b"}, "--profile was specified more than once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := resolveInvocation(append([]string{"mecatui"}, tc.argv...))
			if res.err == nil || !strings.Contains(res.err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", res.err, tc.want)
			}
		})
	}
}

func TestProvidersLoginHelpAndRemoteRefusalTouchNothing(t *testing.T) {
	e := newProfileWiringEnv(t)
	work := mustProfilePaths(t, workSelection())
	for _, argv := range [][]string{
		{"providers", "login", "--help"},
		{"providers", "login", "-h"},
		{"providers", "login", "chatgpt", "--help"},
		{"providers", "login", "--profile", "work", "--help"},
		{"--profile", "work", "providers", "login", "chatgpt", "--no-browser", "-h"},
	} {
		res := resolveInvocation(append([]string{"mecatui"}, argv...))
		if res.err != nil || res.mode != modeProviderCredential || res.providerAction != providerActionLogin || len(res.remaining) != 1 || res.remaining[0] != helpLongFlag {
			t.Fatalf("%q resolved to %+v", argv, res)
		}
		var stderr bytes.Buffer
		if err := testProviderCommands().runCredential(context.Background(), res, io.Discard, &stderr); !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr.String(), "--credential-store auto|keyring|file") {
			t.Fatalf("%q help err=%v stderr=%q", argv, err, stderr.String())
		}
		if handled, err := runProviderMode(res); !handled || !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("%q runProviderMode = %v, %v", argv, handled, err)
		}
	}
	assertNotExist(t, work.ConfigDir)
	assertNotExist(t, filepath.Join(e.config, "mecatl", "chatgpt"))

	for _, action := range []string{providerActionLogin, providerActionLogout} {
		res := resolveInvocation([]string{"mecatui", "connect", "example.test:443", "providers", action, "chatgpt"})
		if res.err == nil {
			if res.mode != modeConnect {
				t.Fatalf("connect providers %s resolved to %+v", action, res)
			}
			if _, err := parseRunConfig(res); err == nil || !strings.Contains(err.Error(), `unexpected operand "providers"`) {
				t.Fatalf("connect ADDRESS providers %s chatgpt err = %v, want unexpected operand", action, err)
			}
		}
	}
	e.assertPoisonUntouched(t)
}

func TestProvidersLoginRejectsChatGPTFlagsForOtherProviders(t *testing.T) {
	definitions := permconfig.ProviderDefinitions{
		"corp-key":  {ID: "corp-key", Auth: permconfig.ProviderAuth{Method: providerAuthAPIKey}},
		"corp-oidc": {ID: "corp-oidc", Auth: permconfig.ProviderAuth{Method: providerAuthOIDC}},
	}
	for _, tc := range []struct {
		provider string
		flags    []string
		want     string
	}{
		{"openai", []string{"--no-browser"}, "--no-browser is available only for auth.method oidc"},
		{"openai", []string{"--callback-port", "0"}, "--callback-port is available only for chatgpt"},
		{"openai", []string{"--credential-store=auto"}, "--credential-store is available only for chatgpt"},
		{"corp-key", []string{"--no-browser"}, "--no-browser is available only for auth.method oidc"},
		{"corp-key", []string{"--callback-port=2000"}, "--callback-port is available only for chatgpt"},
		{"corp-key", []string{"--credential-store", "file"}, "--credential-store is available only for chatgpt"},
		{"corp-oidc", []string{"--no-browser", "--callback-port", "0"}, "--callback-port is available only for chatgpt"},
		{"corp-oidc", []string{"--credential-store=auto"}, "--credential-store is available only for chatgpt"},
		{toolHiveEndpointID, []string{"--callback-port=0"}, "--callback-port is available only for chatgpt"},
		{toolHiveEndpointID, []string{"--no-browser", "--credential-store", "auto"}, "--credential-store is available only for chatgpt"},
	} {
		t.Run(tc.provider+" "+strings.Join(tc.flags, " "), func(t *testing.T) {
			res := resolveInvocation(append([]string{"mecatui", "providers", "login", tc.provider}, tc.flags...))
			if res.err != nil {
				t.Fatalf("resolve: %v", res.err)
			}
			commands := credentialCommands(providerCredentialConfig{definitions: definitions}, func(context.Context, string) (string, error) {
				t.Fatal("rejected flag reached the API-key prompt")
				return "", nil
			})
			commands.backend.openOIDCRuntime = func(context.Context, permconfig.ProviderDefinition, bool, io.Writer) (nativeEndpointRuntime, error) {
				t.Fatal("rejected flag reached OIDC")
				return nil, nil
			}
			commands.backend.toolHiveLogin = func(context.Context, bool) error { t.Fatal("rejected flag reached ToolHive"); return nil }
			if err := commands.runCredential(context.Background(), res, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestProvidersLoginChatGPTWritesSelectedProfile(t *testing.T) {
	e := newProfileWiringEnv(t)
	res, commands, work, h := chatGPTRoute(t, "providers", "login", "chatgpt", "--credential-store=file", "--profile", "work")
	if res.profile.Profile != "work" {
		t.Fatalf("profile = %+v", res.profile)
	}
	var stdout, stderr bytes.Buffer
	if err := commands.runCredential(context.Background(), res, &stdout, &stderr); err != nil {
		t.Fatalf("login: %v (stderr %q)", err, stderr.String())
	}
	status := chatGPTState(t, work.ChatGPTRoot())
	if status.State != chatgpt.StateActive || status.Backend != credentialbackend.BackendFile {
		t.Fatalf("work profile status = %+v", status)
	}
	assertPrivateDir(t, work.ChatGPTRoot())
	if !strings.Contains(stdout.String(), "Signed in to ChatGPT as "+chatgpttest.Email) || !strings.Contains(stdout.String(), "file credential store") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), chatGPTFileNotice) {
		t.Fatalf("missing same-UID notice: %q", stderr.String())
	}
	if token := h.Snapshot().AccessToken; token == "" || strings.Contains(stdout.String()+stderr.String(), token) || strings.Contains(stdout.String()+stderr.String(), "chatgpt-refresh") {
		t.Fatalf("token leaked or login did not exchange: token=%q out=%q err=%q", token, stdout.String(), stderr.String())
	}
	assertNotExist(t, filepath.Join(e.config, "mecatl", "chatgpt"))
	e.assertPoisonUntouched(t)
}

func TestProvidersLoginChatGPTNoBrowserFixedPortFileNotice(t *testing.T) {
	newProfileWiringEnv(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	callbackPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt", "--no-browser", "--callback-port", strconv.Itoa(callbackPort), "--credential-store", "file")
	var seen chatgpt.LoginOptions
	wireChatGPTHarness(h, &commands, launcherFunc(func(context.Context, string) error {
		t.Error("--no-browser launched a browser")
		return nil
	}), &seen)
	stderr := &syncBuffer{}
	if err := commands.runCredential(context.Background(), res, io.Discard, stderr); err != nil {
		t.Fatalf("login: %v (stderr %q)", err, stderr.String())
	}
	if !seen.NoBrowser || seen.CallbackPort != callbackPort || seen.CredentialStoreMode != credentialbackend.ModeFile || seen.Root != work.ChatGPTRoot() {
		t.Fatalf("login options = %+v", seen)
	}
	out := stderr.String()
	notice, link := strings.Index(out, chatGPTFileNotice), strings.Index(out, chatgpt.AuthorizeEndpoint+"?")
	if notice < 0 || link < 0 || notice > link {
		t.Fatalf("notice must precede the printed URL:\n%s", out)
	}
	urls := h.Snapshot().AuthorizeURLs
	if len(urls) != 1 || urls[0].Query().Has("id_token_hint") || !strings.Contains(urls[0].Query().Get("redirect_uri"), ":"+strconv.Itoa(callbackPort)+"/") {
		t.Fatalf("authorize URLs = %v", urls)
	}
	if strings.Contains(out, "id_token_hint") {
		t.Fatalf("printed URL carries id_token_hint: %s", out)
	}
	if chatGPTState(t, work.ChatGPTRoot()).State != chatgpt.StateActive {
		t.Fatal("no-browser login did not enroll")
	}
}

func TestProvidersLoginChatGPTBrowserDefaultsToAutoWithoutFileNotice(t *testing.T) {
	newProfileWiringEnv(t)
	res, commands, work, h := chatGPTRoute(t, "providers", "login", "--profile", "work", "chatgpt")
	var seen chatgpt.LoginOptions
	stderr := &syncBuffer{}
	opened := 0
	wireChatGPTHarness(h, &commands, launcherFunc(func(ctx context.Context, url string) error {
		opened++
		return h.CompleteAuthorizeURL(ctx, url)
	}), &seen)
	var stdout bytes.Buffer
	if err := commands.runCredential(context.Background(), res, &stdout, stderr); err != nil {
		t.Fatalf("login: %v", err)
	}
	if opened != 1 || seen.NoBrowser || seen.CallbackPort != 0 || seen.CredentialStoreMode != credentialbackend.ModeAuto || seen.URLWriter == nil || seen.OnBackendSelected == nil {
		t.Fatalf("opened=%d options=%+v", opened, seen)
	}
	if strings.Contains(stderr.String(), chatGPTFileNotice) || !strings.Contains(stdout.String(), "keyring credential store") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if status := chatGPTState(t, work.ChatGPTRoot()); status.State != chatgpt.StateActive || status.Backend != credentialbackend.BackendKeyring {
		t.Fatalf("status = %+v", status)
	}
}

// The same-UID notice is written before the browser opens, even when the
// authorization then fails.
func TestProvidersLoginChatGPTFileNoticePrecedesBrowserOnFailure(t *testing.T) {
	const canary = "SECRET-DESCRIPTION-CANARY"
	for _, tc := range []struct {
		name    string
		knobs   func(*chatgpttest.Knobs)
		cancel  bool
		wantErr func(error) bool
		want    string
	}{
		{name: "access denied", knobs: func(k *chatgpttest.Knobs) { k.Callback = chatgpttest.ErrorCallback("access_denied", canary) },
			wantErr: func(err error) bool { return err != nil }, want: "not authorized (access_denied)"},
		{name: "plan usage", knobs: func(k *chatgpttest.Knobs) { k.Scope = chatgpttest.ScopeWithoutPlanUsage },
			wantErr: func(err error) bool { return err != nil }, want: "approve ChatGPT plan usage"},
		{name: "cancelled", cancel: true,
			wantErr: func(err error) bool { return errors.Is(err, errProviderCredentialCancelled) }, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newProfileWiringEnv(t)
			res, commands, _, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt", "--credential-store=file")
			if tc.knobs != nil {
				h.Set(tc.knobs)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stderr := &syncBuffer{}
			var atLaunch string
			wireChatGPTHarness(h, &commands, launcherFunc(func(launchCtx context.Context, url string) error {
				atLaunch = stderr.String()
				if tc.cancel {
					cancel()
					return nil
				}
				return h.CompleteAuthorizeURL(launchCtx, url)
			}), nil)
			var stdout bytes.Buffer
			err := commands.runCredential(ctx, res, &stdout, stderr)
			if !tc.wantErr(err) || (tc.want != "" && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if !strings.Contains(atLaunch, chatGPTFileNotice) {
				t.Fatalf("stderr at browser launch = %q, want the same-UID notice first", atLaunch)
			}
			if strings.Contains(err.Error()+stdout.String()+stderr.String(), canary) {
				t.Fatalf("provider description leaked: %v", err)
			}
			if strings.Contains(stdout.String(), "Signed in") {
				t.Fatalf("failed login claimed success: %q", stdout.String())
			}
		})
	}
}

func TestProvidersLoginChatGPTAccessDeniedSavesNoTokens(t *testing.T) {
	newProfileWiringEnv(t)
	res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
	h.Set(func(k *chatgpttest.Knobs) { k.Callback = chatgpttest.ErrorCallback("access_denied", "raw description") })
	err := commands.runCredential(context.Background(), res, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "access_denied") || strings.Contains(err.Error(), "raw description") ||
		!strings.Contains(err.Error(), "`mecatui --profile work providers login chatgpt`") {
		t.Fatalf("err = %v", err)
	}
	if h.Snapshot().AccessToken != "" || chatGPTState(t, work.ChatGPTRoot()).State == chatgpt.StateActive {
		t.Fatal("denied authorization saved tokens")
	}
}

func TestProvidersLoginChatGPTPlanUsageThenConsent(t *testing.T) {
	newProfileWiringEnv(t)
	res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
	full := strings.Join(chatgpt.DefaultScopes, " ")
	h.Set(func(k *chatgpttest.Knobs) { k.Scope = chatgpttest.ScopeWithoutPlanUsage })
	var stdout bytes.Buffer
	err := commands.runCredential(context.Background(), res, &stdout, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "sign-in succeeded") ||
		!strings.Contains(err.Error(), "run `mecatui --profile work providers login chatgpt` again and approve ChatGPT plan usage") {
		t.Fatalf("partial login err = %v", err)
	}
	if status := chatGPTState(t, work.ChatGPTRoot()); status.State != chatgpt.StatePlanUsageDisabled {
		t.Fatalf("state after partial login = %q", status.State)
	}
	h.Set(func(k *chatgpttest.Knobs) { k.Scope = full })
	if err := commands.runCredential(context.Background(), res, &stdout, io.Discard); err != nil {
		t.Fatalf("consent login: %v", err)
	}
	urls := h.Snapshot().AuthorizeURLs
	if len(urls) != 2 || urls[0].Query().Get("prompt") == "consent" || urls[1].Query().Get("prompt") != "consent" {
		t.Fatalf("authorize URLs = %v", urls)
	}
	if chatGPTState(t, work.ChatGPTRoot()).State != chatgpt.StateActive {
		t.Fatal("consent login did not enable plan usage")
	}
}

func TestProvidersLoginChatGPTCancellationReportsCreatedDirectory(t *testing.T) {
	newProfileWiringEnv(t)
	res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wireChatGPTHarness(h, &commands, launcherFunc(func(context.Context, string) error { cancel(); return nil }), nil)
	var stderr bytes.Buffer
	err := commands.runCredential(ctx, res, io.Discard, &stderr)
	if !errors.Is(err, errProviderCredentialCancelled) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"Cancelled; ChatGPT sign-in did not complete", "`mecatui --profile work providers status chatgpt`", "A local credential directory may have been created; it was not removed."} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr %q missing %q", stderr.String(), want)
		}
	}
	// A second cancellation with the root present omits the created-directory note.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	wireChatGPTHarness(h, &commands, launcherFunc(func(context.Context, string) error { cancel(); return nil }), nil)
	stderr.Reset()
	if err := commands.runCredential(ctx, res, io.Discard, &stderr); !errors.Is(err, errProviderCredentialCancelled) || strings.Contains(stderr.String(), "may have been created") {
		t.Fatalf("second cancellation err=%v stderr=%q", err, stderr.String())
	}
	assertPrivateDir(t, work.ChatGPTRoot())
}

func TestProvidersLoginChatGPTBrowserAndCallbackRecovery(t *testing.T) {
	t.Run("browser launch", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, _, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
		h.Set(func(k *chatgpttest.Knobs) { k.LaunchErr = fmt.Errorf("no display: %w", oauthlogin.ErrBrowserLaunch) })
		err := commands.runCredential(context.Background(), res, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "`mecatui --profile work providers login chatgpt --no-browser`") || !strings.Contains(err.Error(), "--callback-port PORT") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("busy callback port", func(t *testing.T) {
		newProfileWiringEnv(t)
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		busy := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		res, commands, _, _ := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt", "--no-browser", "--callback-port", busy)
		err = commands.runCredential(context.Background(), res, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "port "+busy+" ") || strings.Contains(err.Error(), "8666") {
			t.Fatalf("err = %v, want busy port %s named", err, busy)
		}
	})
	t.Run("backend conflict", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt", "--credential-store=file")
		h.Enroll(chatgpt.StateActive) // pins keyring at work's root
		err := commands.runCredential(context.Background(), res, io.Discard, io.Discard)
		if !strings.Contains(fmt.Sprint(err), "pinned") || !strings.Contains(err.Error(), "`mecatui --profile work providers status chatgpt`") || !strings.Contains(err.Error(), "removing the local chatgpt/ store directory") {
			t.Fatalf("err = %v", err)
		}
		if status := chatGPTState(t, work.ChatGPTRoot()); status.Backend != credentialbackend.BackendKeyring {
			t.Fatalf("conflict changed the pinned backend: %+v", status)
		}
	})
	t.Run("unsafe root", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, work, _ := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
		writeProfileTestFile(t, work.ChatGPTRoot(), "not a directory")
		commands.backend.chatGPTLogin = func(context.Context, chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
			t.Fatal("login ran over an unsafe root")
			return chatgpt.LoginResult{}, nil
		}
		err := commands.runCredential(context.Background(), res, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "credential storage is unavailable") || !strings.Contains(err.Error(), "`mecatui --profile work providers login chatgpt`") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProvidersLoginChatGPTErrorGuidance(t *testing.T) {
	const canary = "SENSITIVE-CAUSE-CANARY"
	wrapped := func(err error) error { return fmt.Errorf("outer %s: %w", canary, err) }
	for _, tc := range []struct {
		name  string
		err   error
		wants []string
	}{
		{"key unavailable", wrapped(chatgpt.ErrKeyUnavailable), []string{"unlock your OS keyring", "remove the local chatgpt/ store directory", "`mecatui --profile work providers login chatgpt --credential-store=file`"}},
		{"backend conflict", wrapped(chatgpt.ErrBackendConflict), []string{"pinned", "`mecatui --profile work providers status chatgpt`", "owner-only plaintext"}},
		{"secret service", wrapped(chatgpt.ErrSecretServiceDetection), []string{"unlock or start your keyring", "`mecatui --profile work providers login chatgpt --credential-store=file`", "owner-only plaintext"}},
		{"store unavailable", wrapped(credentialstore.ErrUnavailable), []string{"credential storage is unavailable", "`mecatui --profile work providers login chatgpt`"}},
		{"identity mismatch", wrapped(chatgpt.ErrIdentityMismatch), []string{"different account", "`mecatui --profile work providers logout chatgpt`"}},
		{"invalid client", wrapped(chatgpt.ErrInvalidClient), []string{"rejected the saved client registration", "`mecatui --profile work providers login chatgpt`"}},
		{"state invalid", wrapped(chatgpt.ErrStateInvalid), []string{"invalid or unsafe", "`mecatui --profile work providers status chatgpt`"}},
		{"timeout", wrapped(context.DeadlineExceeded), []string{"timed out", "five minutes"}},
		{"busy ephemeral", wrapped(&oauthlogin.CallbackBindError{Reason: oauthlogin.CallbackBindAddressInUse}), []string{"loopback callback listener"}},
		{"generic", errors.New(canary), []string{"ChatGPT sign-in failed", "`mecatui --profile work providers status chatgpt`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newProfileWiringEnv(t)
			res, commands, _, _ := chatGPTRoute(t, "--profile", "work", "providers", "login", "chatgpt")
			commands.backend.chatGPTLogin = func(context.Context, chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
				return chatgpt.LoginResult{}, tc.err
			}
			var stdout, stderr bytes.Buffer
			err := commands.runCredential(context.Background(), res, &stdout, &stderr)
			if err == nil {
				t.Fatal("error swallowed")
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err %q missing %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "8666") || strings.Contains(err.Error()+stdout.String()+stderr.String(), canary) {
				t.Fatalf("unsafe diagnostic: %v", err)
			}
		})
	}
}

func TestProvidersLogoutChatGPT(t *testing.T) {
	t.Run("confirmed revocation", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
		h.Enroll(chatgpt.StateActive)
		var stdout, stderr bytes.Buffer
		if err := commands.runCredential(context.Background(), res, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"Cleared local ChatGPT credentials", "registration is retained", "`mecatui --profile work providers login chatgpt`", "Remote token revocation confirmed."} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout %q missing %q", stdout.String(), want)
			}
		}
		if stderr.Len() != 0 || len(h.Snapshot().Revocations) != 1 || chatGPTState(t, work.ChatGPTRoot()).State != chatgpt.StateSignedOut {
			t.Fatalf("stderr=%q revocations=%d", stderr.String(), len(h.Snapshot().Revocations))
		}
		// Logging out again has no token to revoke.
		stdout.Reset()
		if err := commands.runCredential(context.Background(), res, &stdout, &stderr); err != nil || !strings.Contains(stdout.String(), "No local refresh token was present") {
			t.Fatalf("second logout err=%v stdout=%q", err, stdout.String())
		}
	})
	t.Run("unconfirmed revocation", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
		h.Enroll(chatgpt.StateActive)
		h.Set(func(k *chatgpttest.Knobs) { k.RevokeStatus = http.StatusBadRequest })
		var stdout, stderr bytes.Buffer
		if err := commands.runCredential(context.Background(), res, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), "Cleared local ChatGPT credentials") || strings.Contains(stdout.String(), "confirmed.") ||
			!strings.Contains(stderr.String(), "remote token revocation could not be confirmed") {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if chatGPTState(t, work.ChatGPTRoot()).State != chatgpt.StateSignedOut {
			t.Fatal("unconfirmed revocation did not clear local tokens")
		}
	})
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"key unavailable", chatgpt.ErrKeyUnavailable, "unlock your OS keyring"},
		{"state invalid", chatgpt.ErrStateInvalid, "invalid or unsafe"},
		{"secret service", chatgpt.ErrSecretServiceDetection, "OS keyring could not be reached"},
	} {
		t.Run("failure "+tc.name, func(t *testing.T) {
			newProfileWiringEnv(t)
			res, commands, _, _ := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
			commands.backend.chatGPTInspect = func(string) (chatgpt.Status, error) { return chatgpt.Status{State: chatgpt.StateActive}, nil }
			commands.backend.chatGPTLogout = func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
				return chatgpt.LogoutResult{HadTokens: true}, fmt.Errorf("wrapped: %w", tc.err)
			}
			var stdout, stderr bytes.Buffer
			err := commands.runCredential(context.Background(), res, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "ChatGPT logout failed; local credentials may remain stored") || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "`mecatui --profile work providers status chatgpt`") {
				t.Fatalf("err = %v", err)
			}
			if strings.Contains(strings.ToLower(stdout.String()+stderr.String()+err.Error()), "cleared") {
				t.Fatalf("failed logout claimed clearing: stdout=%q stderr=%q err=%v", stdout.String(), stderr.String(), err)
			}
		})
	}
	t.Run("unenrolled is a passive no-op", func(t *testing.T) {
		e := newProfileWiringEnv(t)
		res, commands, work, h := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
		commands.backend.chatGPTLogout = func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
			t.Fatal("unenrolled logout opened the store")
			return chatgpt.LogoutResult{}, nil
		}
		var stdout bytes.Buffer
		if err := commands.runCredential(context.Background(), res, &stdout, io.Discard); err != nil || !strings.Contains(stdout.String(), "chatgpt is not enrolled locally") {
			t.Fatalf("err=%v stdout=%q", err, stdout.String())
		}
		assertNotExist(t, work.ConfigDir)
		if h.Keyring.Calls() != 0 {
			t.Fatal("unenrolled logout reached the keyring")
		}
		e.assertPoisonUntouched(t)
	})
	t.Run("cancelled", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, _, _ := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
		commands.backend.chatGPTInspect = func(string) (chatgpt.Status, error) { return chatgpt.Status{State: chatgpt.StateActive}, nil }
		commands.backend.chatGPTLogout = func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
			return chatgpt.LogoutResult{}, context.Canceled
		}
		var stdout, stderr bytes.Buffer
		err := commands.runCredential(context.Background(), res, &stdout, &stderr)
		if !errors.Is(err, errProviderCredentialCancelled) {
			t.Fatalf("err = %v, want errProviderCredentialCancelled", err)
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "Cancelled; ChatGPT logout failed; local credentials may remain stored.") ||
			!strings.Contains(stderr.String(), "`mecatui --profile work providers status chatgpt`") {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})
	t.Run("inspect error still attempts logout", func(t *testing.T) {
		newProfileWiringEnv(t)
		res, commands, _, _ := chatGPTRoute(t, "--profile", "work", "providers", "logout", "chatgpt")
		commands.backend.chatGPTInspect = func(string) (chatgpt.Status, error) {
			return chatgpt.Status{}, errors.New("unreadable metadata")
		}
		called := false
		commands.backend.chatGPTLogout = func(context.Context, chatgpt.LogoutOptions) (chatgpt.LogoutResult, error) {
			called = true
			return chatgpt.LogoutResult{HadTokens: true, RevocationConfirmed: true}, nil
		}
		var stdout, stderr bytes.Buffer
		if err := commands.runCredential(context.Background(), res, &stdout, &stderr); err != nil {
			t.Fatalf("err = %v", err)
		}
		if !called || !strings.Contains(stdout.String(), "Cleared local ChatGPT credentials") || stderr.Len() != 0 {
			t.Fatalf("called=%t stdout=%q stderr=%q", called, stdout.String(), stderr.String())
		}
	})
}

func TestProvidersStatusChatGPT(t *testing.T) {
	t.Run("unenrolled", func(t *testing.T) {
		e := newProfileWiringEnv(t)
		_, commands, work, _ := chatGPTRoute(t, "--profile", "work", "providers")
		var bare bytes.Buffer
		if err := commands.runStatus(context.Background(), invocationResolution{mode: modeProviderStatus, providerAction: providerActionStatus}, &bare, io.Discard); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(bare.String(), "chatgpt") {
			t.Fatalf("unenrolled chatgpt listed in bare status:\n%s", bare.String())
		}
		var named bytes.Buffer
		if err := commands.runStatus(context.Background(), invocationResolution{mode: modeProviderStatus, providerAction: providerActionStatus, providerName: "chatgpt"}, &named, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"chatgpt (built-in)", "Authentication: not enrolled", "Auth method: oauth", "Source: none", "Next step: run `mecatui --profile work providers login chatgpt`"} {
			if !strings.Contains(named.String(), want) {
				t.Errorf("status chatgpt missing %q:\n%s", want, named.String())
			}
		}
		assertNotExist(t, work.ConfigDir)
		e.assertPoisonUntouched(t)
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, h *chatgpttest.Harness)
		wants []string
	}{
		{"active keyring", func(_ *testing.T, h *chatgpttest.Harness) { h.Enroll(chatgpt.StateActive) }, []string{
			"Authentication: signed in (user@example.com; ChatGPT plan usage enabled)", "Source: ChatGPT local store (keyring)",
			"Default model: explicit model selector required", "Next step: select a default with `mecatui --profile work providers set-default chatgpt MODEL`"}},
		{"active file", func(t *testing.T, h *chatgpttest.Harness) {
			o := h.LoginOptions()
			o.CredentialStoreMode = credentialbackend.ModeFile
			if _, err := chatgpt.Login(context.Background(), o); err != nil {
				t.Fatal(err)
			}
		}, []string{"signed in (user@example.com; ChatGPT plan usage enabled)", "Source: ChatGPT local store (file)"}},
		{"plan usage disabled", func(_ *testing.T, h *chatgpttest.Harness) { h.Enroll(chatgpt.StatePlanUsageDisabled) }, []string{
			"Authentication: signed in (user@example.com; ChatGPT plan usage not enabled)", "Source: ChatGPT local store (keyring)",
			"Next step: run `mecatui --profile work providers login chatgpt` and approve ChatGPT plan usage"}},
		{"signed out", func(_ *testing.T, h *chatgpttest.Harness) { h.Enroll(chatgpt.StateSignedOut) }, []string{
			"Authentication: signed out (user@example.com; registration retained)", "Source: ChatGPT local store (keyring)",
			"Next step: run `mecatui --profile work providers login chatgpt`"}},
		{"unreadable", func(t *testing.T, h *chatgpttest.Harness) {
			writeProfileTestFile(t, filepath.Join(h.Root, "registrations.json"), "{not json")
		}, []string{"Authentication: local credential state unreadable", "Source: ChatGPT local store\n", "Next step: run `mecatui --profile work providers login chatgpt`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newProfileWiringEnv(t)
			_, commands, _, h := chatGPTRoute(t, "--profile", "work", "providers")
			tc.setup(t, h)
			h.Keyring.ResetCalls()
			for _, res := range []invocationResolution{
				{mode: modeProviderStatus, providerAction: providerActionStatus},
				{mode: modeProviderStatus, providerAction: providerActionStatus, providerName: "chatgpt"},
			} {
				var out bytes.Buffer
				if err := commands.runStatus(context.Background(), res, &out, io.Discard); err != nil {
					t.Fatal(err)
				}
				for _, want := range append([]string{"chatgpt (built-in)", "Auth method: oauth"}, tc.wants...) {
					if !strings.Contains(out.String(), want) {
						t.Errorf("status %q missing %q:\n%s", res.providerName, want, out.String())
					}
				}
			}
			if h.Keyring.Calls() != 0 {
				t.Fatal("passive status reached the keyring")
			}
		})
	}

	t.Run("sanitized email and selected default", func(t *testing.T) {
		commands := testProviderCommands()
		commands.backend.chatGPTInspect = func(string) (chatgpt.Status, error) {
			return chatgpt.Status{State: chatgpt.StateActive, Email: "evil\x1b[31m@example.com", Backend: credentialbackend.BackendFile}, nil
		}
		commands.backend.inspect = providerInspectionLoader(providerInspection{selectedProvider: "chatgpt", selectedModel: "gpt-5.4"})
		var out bytes.Buffer
		if err := commands.runStatus(context.Background(), invocationResolution{mode: modeProviderStatus}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "\x1b") || !strings.Contains(out.String(), "signed in (evil[31m@example.com;") ||
			!strings.Contains(out.String(), "[selected default]") || !strings.Contains(out.String(), "Default model: gpt-5.4") || !strings.Contains(out.String(), "Source: ChatGPT local store (file)") {
			t.Fatalf("status:\n%q", out.String())
		}
	})
}

func TestProvidersSetupChatGPT(t *testing.T) {
	active := func(email string) func(string) (chatgpt.Status, error) {
		return func(string) (chatgpt.Status, error) {
			return chatgpt.Status{State: chatgpt.StateActive, Email: email, Backend: credentialbackend.BackendKeyring}, nil
		}
	}
	for _, tc := range []struct {
		name        string
		inspect     func(string) (chatgpt.Status, error)
		answers     []string
		wantPrompt  string
		wantLogin   bool
		wantPrompts int
	}{
		{"reuse active", active("user@example.com"), []string{"y", "n"}, "Reuse the saved ChatGPT registration (user@example.com; credentials not verified)? [y/N; no signs in again]", false, 2},
		{"reauth active", active(""), []string{"n", "n"}, "Reuse the saved ChatGPT registration (credentials not verified)? [y/N; no signs in again]", true, 2},
		{"not enrolled", chatGPTNotEnrolled, []string{"n"}, "", true, 1},
		{"signed out", func(string) (chatgpt.Status, error) { return chatgpt.Status{State: chatgpt.StateSignedOut}, nil }, []string{"n"}, "", true, 1},
		{"plan usage disabled", func(string) (chatgpt.Status, error) {
			return chatgpt.Status{State: chatgpt.StatePlanUsageDisabled}, nil
		}, []string{"n"}, "", true, 1},
		{"unreadable", func(string) (chatgpt.Status, error) { return chatgpt.Status{}, errors.New("corrupt") }, []string{"n"}, "", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newProfileWiringEnv(t)
			commands := testProviderCommands()
			commands.paths = mustProfilePaths(t, workSelection())
			commands.backend.chatGPTInspect = tc.inspect
			var prompts []string
			answers := tc.answers
			commands.terminal.readField = func(_ context.Context, prompt string) (string, error) {
				prompts = append(prompts, prompt)
				if len(answers) == 0 {
					t.Fatalf("unexpected prompt %q", prompt)
				}
				answer := answers[0]
				answers = answers[1:]
				return answer, nil
			}
			logins := 0
			commands.backend.chatGPTLogin = func(_ context.Context, opts chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
				logins++
				if opts.Root != commands.paths.ChatGPTRoot() {
					t.Errorf("login root = %q", opts.Root)
				}
				return chatgpt.LoginResult{Email: "user@example.com", Backend: credentialbackend.BackendKeyring}, nil
			}
			var stdout bytes.Buffer
			if err := commands.runSetup(context.Background(), invocationResolution{mode: modeProviderSetup, providerName: "chatgpt"}, &stdout, io.Discard); err != nil {
				t.Fatal(err)
			}
			if (logins == 1) != tc.wantLogin || len(prompts) != tc.wantPrompts {
				t.Fatalf("logins=%d prompts=%q", logins, prompts)
			}
			if tc.wantPrompt != "" && prompts[0] != tc.wantPrompt {
				t.Fatalf("prompt = %q, want %q", prompts[0], tc.wantPrompt)
			}
			if last := prompts[len(prompts)-1]; last != "Set this provider as the embedded deployment default? [y/N]" {
				t.Fatalf("setup did not offer a default: %q", prompts)
			}
		})
	}

	t.Run("failed sign-in offers no default", func(t *testing.T) {
		newProfileWiringEnv(t)
		commands := testProviderCommands()
		commands.paths = mustProfilePaths(t, workSelection())
		commands.terminal.readField = providerInput(t)
		commands.backend.chatGPTLogin = func(context.Context, chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
			return chatgpt.LoginResult{}, chatgpt.ErrInvalidClient
		}
		if err := commands.runSetup(context.Background(), invocationResolution{mode: modeProviderSetup, providerName: "chatgpt"}, io.Discard, io.Discard); err == nil {
			t.Fatal("failed sign-in succeeded")
		}
	})

	t.Run("selects deployment default on yes", func(t *testing.T) {
		newProfileWiringEnv(t)
		commands := testProviderCommands()
		commands.paths = mustProfilePaths(t, workSelection())
		commands.backend.chatGPTInspect = chatGPTNotEnrolled
		commands.terminal.readField = providerInput(t, "y", "gpt-5.4")
		logins := 0
		commands.backend.chatGPTLogin = func(_ context.Context, opts chatgpt.LoginOptions) (chatgpt.LoginResult, error) {
			logins++
			if opts.Root != commands.paths.ChatGPTRoot() || opts.CredentialStoreMode != credentialbackend.ModeAuto {
				t.Errorf("login opts = %+v", opts)
			}
			return chatgpt.LoginResult{Email: "user@example.com", Backend: credentialbackend.BackendKeyring}, nil
		}
		commands.backend.resolveDefault = func(_ context.Context, provider, model string) (string, string, error) {
			if provider != chatGPTEndpointID || model != "gpt-5.4" {
				t.Fatalf("resolveDefault = (%q, %q)", provider, model)
			}
			return chatGPTEndpointID, "gpt-5.4", nil
		}
		commands.backend.settingsPath = func() string { return "/safe/settings.yaml" }
		defaultsCalled := false
		commands.backend.updateDefaults = func(_ context.Context, path string, update permconfig.DefaultUpdate) (authfile.CommitState, error) {
			defaultsCalled = true
			if path != "/safe/settings.yaml" || update != (permconfig.DefaultUpdate{Provider: chatGPTEndpointID, Model: "gpt-5.4"}) {
				t.Fatalf("updateDefaults = (%q, %+v)", path, update)
			}
			return authfile.CommitDurable, nil
		}
		var stdout bytes.Buffer
		if err := commands.runSetup(context.Background(), invocationResolution{mode: modeProviderSetup, providerName: "chatgpt"}, &stdout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if logins != 1 || !defaultsCalled {
			t.Fatalf("logins=%d defaultsCalled=%t, want login followed by default selection", logins, defaultsCalled)
		}
	})
}

func TestChatGPTLoginCommandReachesEmbeddedServer(t *testing.T) {
	chatGPTHome(t, false)
	ws := canonicalTempDir(t)
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"--workspace", ws}, "mecatui providers login chatgpt"},
		{[]string{"--profile", "work", "--workspace", ws}, "mecatui --profile work providers login chatgpt"},
	} {
		cfg := profileRunConfig(t, tc.argv...)
		if got := embeddedConfig(cfg, port.NopDiagnostics{}).ChatGPTLoginCommand; got != tc.want {
			t.Errorf("%q: ChatGPTLoginCommand = %q, want %q", tc.argv, got, tc.want)
		}
		if err := validateEmbeddedProvider(cfg); err == nil || !strings.Contains(err.Error(), "`"+tc.want+"`") {
			t.Errorf("%q: validateEmbeddedProvider = %v, want %q", tc.argv, err, tc.want)
		}
	}
}

func TestProfilePathsChatGPTRootIsProfileScoped(t *testing.T) {
	e := newProfileWiringEnv(t)
	def := mustProfilePaths(t, profileSelection{})
	work := mustProfilePaths(t, workSelection())
	if got, want := def.ChatGPTRoot(), filepath.Join(e.config, "mecatl", "chatgpt"); got != want {
		t.Fatalf("default ChatGPTRoot = %q, want %q", got, want)
	}
	if got, want := work.ChatGPTRoot(), filepath.Join(work.ConfigDir, "chatgpt"); got != want {
		t.Fatalf("work ChatGPTRoot = %q, want %q", got, want)
	}
	if _, err := os.Lstat(work.ConfigDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ChatGPTRoot created the profile")
	}
}
