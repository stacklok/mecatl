package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/adapter/llmresilience"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
	"github.com/stacklok/mecatl/provider/openai"
)

// chatGPTConfig points cfg at the harness root, transport, keyring, and clock.
func chatGPTConfig(f *chatgpttest.Harness, cfg Config) Config {
	cfg.ChatGPTRoot = f.Root
	cfg.chatGPTTransport = f
	cfg.chatGPTKeyring = f.Keyring
	cfg.chatGPTNow = f.Clock.Now
	return cfg
}

const (
	// testChatGPTServerHostRunCmd is the default (empty ChatGPTLoginCommand) remedy.
	testChatGPTServerHostRunCmd = "run `mecatui providers login chatgpt` on the server host"
	// testChatGPTProfileLoginCommand is a profile-scoped ChatGPTLoginCommand.
	testChatGPTProfileLoginCommand = "mecatui --profile work providers login chatgpt"
	testChatGPTProfileRunCmd       = "run `" + testChatGPTProfileLoginCommand + "`"
)

// --- Registry tests ---------------------------------------------------------

// TestChatGPTUnconfiguredRootOmitsEntry proves an empty root, a missing root,
// and a root without registrations.json register nothing and never reach the
// keyring, even with a real registration planted elsewhere.
func TestChatGPTUnconfiguredRootOmitsEntry(t *testing.T) {
	planted := chatgpttest.New(t)
	planted.Enroll(chatgpt.StateActive)
	spy := &chatgpttest.MemKeyring{Fail: true}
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
			cfg := Config{Model: "gpt-5.4", ChatGPTRoot: root, chatGPTKeyring: spy, chatGPTTransport: planted}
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
	if got := spy.Calls(); got != 0 {
		t.Fatalf("spy keyring calls = %d, want 0", got)
	}
}

func TestChatGPTUnreadableRegistrationDegradesUnlessForcedOrSole(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(t *testing.T, f *chatgpttest.Harness)
	}{
		{
			name: "corrupt registrations.json",
			corrupt: func(t *testing.T, f *chatgpttest.Harness) {
				f.Enroll(chatgpt.StateActive)
				if err := os.WriteFile(filepath.Join(f.Root, "registrations.json"), []byte("{not json"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unsafe root permissions",
			corrupt: func(t *testing.T, f *chatgpttest.Harness) {
				if err := os.MkdirAll(f.Root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(f.Root, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := chatgpttest.New(t)
			tc.corrupt(t, f)
			if ChatGPTAvailable(chatGPTConfig(f, Config{})) {
				t.Fatal("ChatGPTAvailable = true for unreadable root")
			}

			diag := &toolhiveLevelDiag{}
			reg, err := buildProviderRegistry(chatGPTConfig(f, Config{Model: "gpt-5.4", Diagnostics: diag}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-api"}))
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
				_, err := buildProviderRegistry(chatGPTConfig(f, cfg), fakeEnv(env))
				if err == nil || !strings.Contains(err.Error(), "chatgpt") {
					t.Fatalf("%s: error = %v, want chatgpt inspection failure", name, err)
				}
				resolveCfg := chatGPTConfig(f, cfg)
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
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	if !ChatGPTAvailable(chatGPTConfig(f, Config{})) {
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
		reg, err := buildProviderRegistry(chatGPTConfig(f, Config{Model: "gpt-5.4"}), fakeEnv(tc.env))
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
	for _, state := range []chatgpt.EnrollmentState{chatgpt.StateSignedOut, chatgpt.StatePlanUsageDisabled} {
		t.Run(string(state), func(t *testing.T) {
			f := chatgpttest.New(t)
			f.Enroll(state)
			f.Keyring.ResetCalls()

			reg, err := buildProviderRegistry(chatGPTConfig(f, Config{Model: "gpt-5.4"}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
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
				_, err := buildProviderRegistry(chatGPTConfig(f, cfg), fakeEnv(env))
				if err == nil || !strings.Contains(err.Error(), testChatGPTServerHostRunCmd) {
					t.Fatalf("%s: error = %v, want %q", name, err, testChatGPTServerHostRunCmd)
				}
				resolveCfg := chatGPTConfig(f, cfg)
				resolveCfg.Model = ""
				resolveCfg.DefaultModel = "gpt-5.4"
				resolveCfg.envDetector = fakeEnv(env)
				if _, _, err := ResolveDeploymentDefault(context.Background(), resolveCfg); err == nil || !strings.Contains(err.Error(), testChatGPTServerHostRunCmd) {
					t.Fatalf("%s: ResolveDeploymentDefault error = %v, want %q", name, err, testChatGPTServerHostRunCmd)
				}
			}
			if got := f.Keyring.Calls(); got != 0 {
				t.Fatalf("startup inspection reached the keyring %d times", got)
			}
		})
	}
}

// TestChatGPTPromptCacheDisabled pins the one-source breakpoint suppression:
// construction and projection agree, and openai is unaffected.
func TestChatGPTPromptCacheDisabled(t *testing.T) {
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	cfg := chatGPTConfig(f, Config{Model: "gpt-5.4"})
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
	hints := newChatGPTLoginHints(Config{})
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: chatgpt.APIBaseURL + "/responses", Err: err} }
	for _, err := range []error{
		chatgpt.ErrNotEnrolled, chatgpt.ErrSignedOut, chatgpt.ErrPlanUsageNotEnabled, chatgpt.ErrInvalidClient,
		fmt.Errorf("chatgpt: %w: %w", chatgpt.ErrSignedOut, chatgpt.ErrIdentityMismatch), chatgpt.ErrStateInvalid,
		chatgpt.ErrKeyUnavailable, chatgpt.ErrBackendConflict, chatgpt.ErrSecretServiceDetection,
		chatgpt.ErrRefusedRequest, chatgpt.ErrRedirectRefused,
		&chatgpt.StatusError{Code: http.StatusUnauthorized}, &chatgpt.StatusError{Code: http.StatusForbidden},
	} {
		got := classifyChatGPTError(wrap(err), hints)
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
	if got := classifyChatGPTError(wrap(chatgpt.ErrKeyUnavailable), hints); !strings.Contains(got.Error(), "--credential-store=file") {
		t.Errorf("key-unavailable guidance = %q", got.Error())
	}
	transient := classifyChatGPTError(wrap(fmt.Errorf("%w: %w", chatgpt.ErrTransientRefresh, &chatgpt.StatusError{Code: http.StatusUnauthorized})), hints)
	if llmresilience.DefaultDisposition(transient) != session.RetryDispositionRetryable || errors.Is(transient, llmresilience.ErrCredentials) {
		t.Errorf("transient refresh classified %v", transient)
	}
	for _, err := range []error{wrap(chatGPTNetErr{}), &chatgpt.StatusError{Code: http.StatusInternalServerError}, errors.New("other")} {
		if got := classifyChatGPTError(err, hints); got != err || chatgpt.ClassifyError(err).IsAuth() {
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
			f := chatgpttest.New(t)
			f.Enroll(chatgpt.StateActive)
			// Expire the access token so ListModels must refresh first.
			f.Clock.Advance(2 * time.Hour)
			f.Set(func(k *chatgpttest.Knobs) {
				k.Refresh = func(int) (int, string) {
					return code, "<html>waf challenge</html>"
				}
			})

			reg, err := buildProviderRegistry(chatGPTConfig(f, Config{Model: "gpt-5.4"}), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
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
			_, err = buildProviderRegistry(chatGPTConfig(f, Config{}), fakeEnv(nil))
			if err == nil || !strings.Contains(err.Error(), "unreachable") || strings.Contains(err.Error(), "unauthorized") {
				t.Fatalf("bootstrap error = %v, want unreachable (not unauthorized)", err)
			}
		})
	}
}

// chatGPTProvider returns the registered chatgpt provider over an active
// fixture with the given retry budget.
func chatGPTProvider(t *testing.T, f *chatgpttest.Harness, cfg Config) (*providerRegistry, port.LLMProvider) {
	t.Helper()
	cfg.Model = "gpt-5.4"
	reg, err := buildProviderRegistry(chatGPTConfig(f, cfg), fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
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
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	cfg := chatGPTConfig(f, Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 2})
	source, err := chatgpt.NewTokenSource(chatgpt.TokenSourceOptions{Root: f.Root, Transport: f, Keyring: f.Keyring, Now: f.Clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	policy, err := chatgpt.NewRequestPolicy(source, f)
	if err != nil {
		t.Fatal(err)
	}
	refused := newOpenAICompatEntryWith(cfg, providerChatGPT, "policy-owned", "https://api.openai.com/v2", newChatGPTCompatOptions(cfg),
		openai.WithHTTPClient(policy.HTTPClientWithFinalTransport(withSessionCorrelationTransport)))
	assertPermanentChatGPTFailure(t, refused.provider, 3, "refused")

	f.Set(func(k *chatgpttest.Knobs) {
		k.Responses = func(int) (int, http.Header, string) {
			return http.StatusTemporaryRedirect, http.Header{"Location": {"https://evil.example/v1/responses"}}, ""
		}
		k.ModelsStatus = http.StatusFound
	})
	reg, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 2})
	assertPermanentChatGPTFailure(t, provider, 3, "refused")
	responses := f.Snapshot().Responses
	if len(responses) != 3 {
		t.Fatalf("redirected /v1/responses calls = %d, want 3 (one per request, no retries)", len(responses))
	}
	entry, _ := reg.Lookup(providerChatGPT)
	if _, err := entry.lister.ListModels(context.Background()); classifyLiveListError(err) != statusUnauthorized || !errors.Is(err, chatgpt.ErrRedirectRefused) {
		t.Fatalf("redirected listing error = %v (%s), want unauthorized", err, classifyLiveListError(err))
	}
}

func TestChatGPTTransientRefreshRetries(t *testing.T) {
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	f.Set(func(k *chatgpttest.Knobs) {
		k.Refresh = func(n int) (int, string) {
			if n == 1 {
				return http.StatusInternalServerError, `{"error":"server_error"}`
			}
			return http.StatusOK, ""
		}
	})
	_, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3})
	f.Clock.Advance(2 * time.Hour) // access token expired, refresh token valid
	text, failed, err := streamChatGPT(t, provider)
	if err != nil || text != "CHATGPT-DONE" {
		t.Fatalf("stream = %q, %v; want success after a transient refresh failure", text, err)
	}
	seen := f.Snapshot()
	if failed != 1 || seen.Refreshes != 2 || len(seen.Responses) != 1 {
		t.Fatalf("failed attempts=%d refreshes=%d responses=%d, want 1/2/1", failed, seen.Refreshes, len(seen.Responses))
	}
	if got := seen.Responses[0].Header.Get("Authorization"); got != "Bearer "+seen.AccessToken {
		t.Fatalf("Authorization = %q, want the refreshed token", got)
	}
}

func TestChatGPTTerminalRefreshSignsOut(t *testing.T) {
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	f.Set(func(k *chatgpttest.Knobs) {
		k.Refresh = func(int) (int, string) { return http.StatusBadRequest, `{"error":"invalid_grant"}` }
	})
	reg, provider := chatGPTProvider(t, f, Config{LLMMaxAttempts: 3, LLMBreakerThreshold: 1})
	f.Clock.Advance(2 * time.Hour)
	assertPermanentChatGPTFailure(t, provider, 1, testChatGPTServerHostRunCmd)
	// The registration is now signed out: later calls fail locally, still once
	// and breaker-neutral, without another refresh.
	assertPermanentChatGPTFailure(t, provider, 2, "signed out")
	if seen := f.Snapshot(); seen.Refreshes != 1 || len(seen.Responses) != 0 {
		t.Fatalf("refreshes=%d responses=%d, want 1/0", seen.Refreshes, len(seen.Responses))
	}
	status, err := chatgpt.InspectStatus(f.Root)
	if err != nil || status.State != chatgpt.StateSignedOut {
		t.Fatalf("InspectStatus = %+v, %v; want signed out", status, err)
	}
	view, err := reg.discovery.request(context.Background(), providerChatGPT, discoveryPicker)
	if err != nil {
		t.Fatal(err)
	}
	got := findProviderStatus(providerStatusProto(reg, view), providerChatGPT)
	if got == nil || got.GetState() != statusUnauthorized || !strings.Contains(got.GetHint(), testChatGPTServerHostRunCmd) {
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

	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	f.Set(func(k *chatgpttest.Knobs) { k.ModelsBody = `{"models":[]}` })
	_, err := buildProviderRegistry(chatGPTConfig(f, Config{}), fakeEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "no picker-visible models") {
		t.Fatalf("bootstrap error = %v, want empty-inventory failure", err)
	}
	if models := f.Snapshot().Models; len(models) != 1 {
		t.Fatalf("bootstrap /v1/models calls = %d, want 1 (store opened)", len(models))
	}
	if n := openFDsUnder(t, f.Root); n != 0 {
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

// chatGPTLoginCases are the two login-command resolutions every hint surface
// must honor: the server-host default and a profile-scoped override.
var chatGPTLoginCases = []struct {
	name       string
	cfg        Config
	runCmd     string // "run `<cmd>`" plus host suffix
	fileCmd    string // file-store command plus host suffix
	wantSuffix bool
}{
	{
		name:       "server host default",
		cfg:        Config{},
		runCmd:     testChatGPTServerHostRunCmd,
		fileCmd:    "`mecatui providers login chatgpt --credential-store=file` on the server host",
		wantSuffix: true,
	},
	{
		name:    "profile scoped",
		cfg:     Config{ChatGPTLoginCommand: "  " + testChatGPTProfileLoginCommand + " \n"},
		runCmd:  testChatGPTProfileRunCmd,
		fileCmd: "`" + testChatGPTProfileLoginCommand + " --credential-store=file`",
	},
}

func TestChatGPTLoginCommands(t *testing.T) {
	for _, tc := range chatGPTLoginCases {
		t.Run(tc.name, func(t *testing.T) {
			bare, suffix := chatGPTLoginCommands(tc.cfg)
			if bare != strings.TrimSpace(bare) || strings.HasPrefix(bare, "run ") || strings.Contains(bare, "`") {
				t.Errorf("bareCmd = %q, want an unwrapped command", bare)
			}
			if (suffix != "") != tc.wantSuffix {
				t.Errorf("hostSuffix = %q, wantSuffix=%v", suffix, tc.wantSuffix)
			}
			h := newChatGPTLoginHints(tc.cfg)
			if h.runCmd != tc.runCmd || h.fileStoreCmd != tc.fileCmd {
				t.Errorf("hints = %+v, want run=%q file=%q", h, tc.runCmd, tc.fileCmd)
			}
		})
	}
	// Whitespace-only is the unset default.
	if bare, suffix := chatGPTLoginCommands(Config{ChatGPTLoginCommand: " \t"}); bare != "mecatui providers login chatgpt" || suffix != " on the server host" {
		t.Errorf("blank command resolved to %q, %q; want the server-host default", bare, suffix)
	}
}

// TestChatGPTAuthGuidanceEveryKind pins the copy for every permanent ErrorKind
// under both login-command resolutions.
func TestChatGPTAuthGuidanceEveryKind(t *testing.T) {
	for _, tc := range chatGPTLoginCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newChatGPTLoginHints(tc.cfg)
			want := map[chatgpt.ErrorKind]string{
				chatgpt.ErrorKeyUnavailable:    "chatgpt credential store key is unavailable: unlock the OS keyring (to switch a keyring-pinned store to owner-only plaintext file storage instead, remove the local chatgpt store directory and re-run " + tc.fileCmd + ")",
				chatgpt.ErrorIdentityMismatch:  "chatgpt signed-in identity changed and was signed out: " + tc.runCmd,
				chatgpt.ErrorPlanUsageDisabled: "chatgpt plan usage is not enabled: " + tc.runCmd + " and approve ChatGPT plan usage",
				chatgpt.ErrorSignedOut:         "chatgpt is signed out: " + tc.runCmd,
				chatgpt.ErrorInvalidClient:     "chatgpt OAuth client was rejected: " + tc.runCmd,
				chatgpt.ErrorStateInvalid:      "chatgpt local credential state is unusable: " + tc.runCmd,
				chatgpt.ErrorPolicyRefused:     "chatgpt request refused by the ChatGPT request policy (non-allow-listed endpoint or redirect)",
				chatgpt.ErrorUnauthorized:      "chatgpt rejected the credentials: " + tc.runCmd,
				chatgpt.ErrorOther:             "chatgpt authentication failed: " + tc.runCmd,
				chatgpt.ErrorTransientRefresh:  "chatgpt authentication failed: " + tc.runCmd,
				chatgpt.ErrorKind(99):          "chatgpt authentication failed: " + tc.runCmd,
			}
			for kind, msg := range want {
				if got := chatGPTAuthGuidance(kind, h); got != msg {
					t.Errorf("kind %d guidance = %q, want %q", kind, got, msg)
				}
			}
			key := chatGPTAuthGuidance(chatgpt.ErrorKeyUnavailable, h)
			for _, dead := range []string{"or run `", "unlock the OS keyring, or"} {
				if strings.Contains(key, dead) {
					t.Errorf("key-unavailable guidance %q still carries the dead-end wording %q", key, dead)
				}
			}
			if !tc.wantSuffix {
				for kind := range want {
					if strings.Contains(chatGPTAuthGuidance(kind, h), "server host") {
						t.Errorf("kind %d guidance mentions the server host under a configured command", kind)
					}
				}
			}
		})
	}
}

// TestChatGPTStatusHintsAndExcludeReasons covers provider_status hints and the
// registry entry's exclusion copy per login-command resolution.
func TestChatGPTStatusHintsAndExcludeReasons(t *testing.T) {
	for _, tc := range chatGPTLoginCases {
		t.Run(tc.name, func(t *testing.T) {
			hints := newChatGPTStatusHints(tc.cfg)
			for state, want := range map[string]string{
				statusUnreachable:  "check connectivity to api.openai.com and retry",
				statusUnauthorized: tc.runCmd + " to sign in again or enable ChatGPT plan usage",
				statusEmpty:        "check the subscription or " + tc.runCmd,
			} {
				if hints[state] != want {
					t.Errorf("hint[%s] = %q, want %q", state, hints[state], want)
				}
			}
			for state, want := range map[chatgpt.EnrollmentState]string{
				chatgpt.StatePlanUsageDisabled: "chatgpt plan usage is not enabled: " + tc.runCmd + " and approve ChatGPT plan usage",
				chatgpt.StateSignedOut:         "chatgpt is signed out: " + tc.runCmd,
			} {
				f := chatgpttest.New(t)
				f.Enroll(state)
				cfg := chatGPTConfig(f, tc.cfg)
				cfg.Model = "gpt-5.4"
				reg, err := buildProviderRegistry(cfg, fakeEnv(map[string]string{"OPENAI_API_KEY": "sk"}))
				if err != nil {
					t.Fatalf("%s: buildProviderRegistry: %v", state, err)
				}
				entry, ok := reg.Lookup(providerChatGPT)
				if !ok || !entry.excludeFromAutoDefault || entry.excludeReason != want {
					t.Errorf("%s: registered=%t excluded=%t reason=%q, want %q", state, ok, entry.excludeFromAutoDefault, entry.excludeReason, want)
				}
				if entry.statusHints[statusUnauthorized] != hints[statusUnauthorized] {
					t.Errorf("%s: entry statusHints[unauthorized] = %q, want %q", state, entry.statusHints[statusUnauthorized], hints[statusUnauthorized])
				}
				reg.Close()
			}
		})
	}
}

// TestChatGPTStreamRemediationUsesConfiguredLoginCommand drives the real
// provider: the terminal-refresh failure and the follow-on signed-out failure
// both carry the configured command, and provider_status projects it.
func TestChatGPTStreamRemediationUsesConfiguredLoginCommand(t *testing.T) {
	for _, tc := range chatGPTLoginCases {
		t.Run(tc.name, func(t *testing.T) {
			f := chatgpttest.New(t)
			f.Enroll(chatgpt.StateActive)
			f.Set(func(k *chatgpttest.Knobs) {
				k.Refresh = func(int) (int, string) { return http.StatusBadRequest, `{"error":"invalid_grant"}` }
			})
			cfg := tc.cfg
			cfg.LLMMaxAttempts, cfg.LLMBreakerThreshold = 3, 1
			reg, provider := chatGPTProvider(t, f, cfg)
			f.Clock.Advance(2 * time.Hour)
			assertPermanentChatGPTFailure(t, provider, 1, tc.runCmd)
			assertPermanentChatGPTFailure(t, provider, 1, "chatgpt is signed out: "+tc.runCmd)
			_, _, err := streamChatGPT(t, provider)
			if err == nil || strings.Contains(err.Error(), "server host") != tc.wantSuffix {
				t.Errorf("stream error %v: server-host suffix presence should be %v", err, tc.wantSuffix)
			}
			view, err := reg.discovery.request(context.Background(), providerChatGPT, discoveryPicker)
			if err != nil {
				t.Fatal(err)
			}
			got := findProviderStatus(providerStatusProto(reg, view), providerChatGPT)
			if want := tc.runCmd + " to sign in again or enable ChatGPT plan usage"; got == nil || got.GetState() != statusUnauthorized || got.GetHint() != want {
				t.Fatalf("provider_status = %v, want unauthorized with hint %q", got, want)
			}
		})
	}
}
