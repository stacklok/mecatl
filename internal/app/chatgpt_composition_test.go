package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/chatgpt"
	"github.com/stacklok/mecatl/internal/testutil/chatgpttest"
	"github.com/stacklok/mecatl/serverkit/server"
)

// chatGPTRunResult drains a run, reporting its terminal result and how many
// model retries it announced.
func chatGPTRunResult(run interface {
	Events() <-chan session.Event
	Approve(string, session.ApprovalVerdict) error
},
) (result session.ResultPayload, retries int) {
	for ev := range run.Events() {
		switch {
		case ev.Type == session.EvPermissionAsk && ev.Ask != nil:
			_ = run.Approve(ev.Ask.AskID, session.VerdictAllowOnce)
		case ev.Type == session.EvModelRetry:
			retries++
		case ev.Type == session.EvResult && ev.Result != nil:
			result = *ev.Result
		}
	}
	return result, retries
}

// TestChatGPTCompositionWireContract drives a full Build with an expired access
// token and ambient OpenAI SDK environment planted. Bootstrap /v1/models and the
// first /v1/responses each refresh transparently, and the outbound requests
// carry exactly the SIWC wire contract.
func TestChatGPTCompositionWireContract(t *testing.T) {
	const sentinel = "AMBIENT-SENTINEL"
	for name, value := range map[string]string{
		"OPENAI_API_KEY":        "sk-" + sentinel,
		"OPENAI_ORG_ID":         "org-" + sentinel,
		"OPENAI_PROJECT_ID":     "proj-" + sentinel,
		"OPENAI_BASE_URL":       "https://evil.example/" + sentinel,
		"OPENAI_CUSTOM_HEADERS": "X-Leak: " + sentinel,
	} {
		t.Setenv(name, value)
	}
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	f.Set(func(k *chatgpttest.Knobs) {
		k.ModelsBody = `{"models":[
			{"slug":"zz-unknown-model","display_name":"Unknown","visibility":"list","context_window":200000},
			{"slug":"hidden-model","visibility":"hide"},
			{"slug":"gpt-5.4","visibility":"list"}]}`
	})
	f.Clock.Advance(2 * time.Hour) // access token expired; refresh token valid

	ctx := context.Background()
	built, err := buildIsolated(t, ctx, chatGPTConfig(f, Config{
		Workspace:            t.TempDir(),
		NoSoul:               true,
		DefaultProvider:      providerChatGPT,
		envDetector:          fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-" + sentinel}),
		liveModelHTTPClient:  offlineHTTPClient(),
		liveModelRefreshSync: true,
	}))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()

	seen := f.Snapshot()
	if seen.Refreshes != 1 || len(seen.Models) != 1 {
		t.Fatalf("bootstrap refreshes=%d /v1/models calls=%d, want 1/1", seen.Refreshes, len(seen.Models))
	}
	if seen.Models[0].URL != "https://api.openai.com/v1/models" {
		t.Fatalf("models URL = %q, want no query (client_version omitted)", seen.Models[0].URL)
	}
	if got := seen.Models[0].Header.Get("Authorization"); got != "Bearer "+seen.AccessToken {
		t.Fatalf("models Authorization = %q, want the refreshed bearer", got)
	}

	byID := map[string]bool{}
	for _, m := range built.Service.ListModels(ctx) {
		if m.GetProviderId() != providerChatGPT {
			continue
		}
		byID[m.GetId()] = true
		if m.GetPromptCached() {
			t.Errorf("%s prompt_cached = true", m.GetId())
		}
		switch m.GetId() {
		case "gpt-5.4":
			if m.GetDisplayName() != "GPT-5.4" {
				t.Errorf("gpt-5.4 display name = %q, want catalog enrichment", m.GetDisplayName())
			}
		case "zz-unknown-model":
			if want := []string{effortLow, effortMedium, effortHigh}; !slices.Equal(m.GetEffortLevels(), want) {
				t.Errorf("unknown model effort levels = %v, want capped %v", m.GetEffortLevels(), want)
			}
		}
	}
	if len(byID) != 2 || !byID["gpt-5.4"] || !byID["zz-unknown-model"] {
		t.Fatalf("chatgpt models = %v, want the two visibility=list models", byID)
	}

	sess, err := built.Service.CreateSessionWithProvider(ctx, "", defaultLimits(), server.ProviderSelector{})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if got := built.Service.ResolvedModel(sess.ID); got.ProviderID != providerChatGPT || got.ModelID != "zz-unknown-model" {
		t.Fatalf("default = %s/%s, want chatgpt/zz-unknown-model (first listed in server order)", got.ProviderID, got.ModelID)
	}
	f.Clock.Advance(2 * time.Hour)
	// Two turns: the second replays an assistant message, where an armed
	// prompt_cache_breakpoint would be placed.
	for _, prompt := range []string{"hello", "again"} {
		run, err := built.Service.StartRun(ctx, sess.ID, prompt)
		if err != nil {
			t.Fatalf("StartRun: %v", err)
		}
		if result, _ := chatGPTRunResult(run); result.Text != "CHATGPT-DONE" {
			t.Fatalf("result = %+v, want CHATGPT-DONE", result)
		}
	}

	seen = f.Snapshot()
	if seen.Refreshes != 2 || len(seen.Responses) != 2 {
		t.Fatalf("refreshes=%d /v1/responses calls=%d, want 2/2", seen.Refreshes, len(seen.Responses))
	}
	for _, req := range seen.Responses {
		assertChatGPTResponsesRequest(t, req, seen.AccessToken, sentinel)
	}
}

func assertChatGPTResponsesRequest(t *testing.T, req chatgpttest.CapturedRequest, token, sentinel string) {
	t.Helper()
	if req.Method != http.MethodPost || req.URL != "https://api.openai.com/v1/responses" {
		t.Fatalf("request target = %s %s", req.Method, req.URL)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+token {
		t.Fatalf("Authorization = %q, want the refreshed bearer", got)
	}
	for _, name := range []string{"OpenAI-Organization", "OpenAI-Project", "ChatGPT-Account-ID", "X-Leak"} {
		if req.Header.Get(name) != "" {
			t.Errorf("request carried %s", name)
		}
	}
	for name, values := range req.Header {
		if strings.Contains(strings.Join(values, ","), sentinel) {
			t.Errorf("header %s carried ambient environment", name)
		}
	}
	if strings.Contains(string(req.Body), sentinel) || strings.Contains(string(req.Body), "prompt_cache_breakpoint") {
		t.Fatalf("body leaked ambient environment or a cache breakpoint: %s", req.Body)
	}
	body := chatGPTBody(t, req.Body)
	if body["store"] != false || body["stream"] != true {
		t.Fatalf("store=%v stream=%v, want false/true", body["store"], body["stream"])
	}
	for _, key := range []string{"prompt_cache_retention", "prompt_cache_key", "max_output_tokens", "temperature", "top_p", "metadata", "previous_response_id"} {
		if _, ok := body[key]; ok {
			t.Errorf("body carried %q", key)
		}
	}
}

// TestChatGPTSignedOutDynamicRelogin: a signed-out or plan-usage-disabled
// chatgpt beside an API-key provider lets Build succeed on the API-key default,
// projects unauthorized with the re-login hint, fails direct turns once and
// breaker-neutrally, and serves requests and listing after an external login
// without a rebuild.
func TestChatGPTSignedOutDynamicRelogin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     chatgpt.EnrollmentState
		wantError string
	}{
		{name: "signed_out", state: chatgpt.StateSignedOut, wantError: "chatgpt is signed out"},
		{name: "plan_disabled", state: chatgpt.StatePlanUsageDisabled, wantError: "chatgpt plan usage is not enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := chatgpttest.New(t)
			f.Enroll(tc.state)
			discoveryClock := chatgpttest.NewClock(chatgpttest.Epoch)
			ctx := context.Background()
			built, err := buildIsolated(t, ctx, chatGPTConfig(f, Config{
				Workspace:            t.TempDir(),
				NoSoul:               true,
				LLMMaxAttempts:       3,
				LLMBreakerThreshold:  1,
				envDetector:          fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-api"}),
				liveModelHTTPClient:  offlineHTTPClient(),
				liveModelRefreshSync: true,
				modelDiscoveryNow:    discoveryClock.Now,
			}))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()

			status := findProviderStatus(built.Service.ProviderStatuses(), providerChatGPT)
			if status == nil || status.GetState() != statusUnauthorized || !strings.Contains(status.GetHint(), testChatGPTServerHostRunCmd) {
				t.Fatalf("chatgpt provider_status = %v, want unauthorized with login hint", status)
			}
			sess, err := built.Service.CreateSessionWithProvider(ctx, "", defaultLimits(), server.ProviderSelector{})
			if err != nil {
				t.Fatal(err)
			}
			if got := built.Service.ResolvedModel(sess.ID).ProviderID; got != providerOpenAI {
				t.Fatalf("default provider = %q, want openai", got)
			}

			selector := server.ProviderSelector{ProviderID: providerChatGPT, ModelID: "gpt-5.4"}
			for range 2 { // beyond the breaker threshold
				sess, err := built.Service.CreateSessionWithProvider(ctx, "", defaultLimits(), selector)
				if err != nil {
					t.Fatalf("create chatgpt session: %v", err)
				}
				run, err := built.Service.StartRun(ctx, sess.ID, "hello")
				if err != nil {
					t.Fatalf("StartRun: %v", err)
				}
				result, retries := chatGPTRunResult(run)
				if result.Stop != session.StopError || !strings.Contains(result.Error, tc.wantError) ||
					!strings.Contains(result.Error, testChatGPTServerHostRunCmd) || retries != 0 ||
					result.Disposition != session.RetryDispositionPermanent {
					t.Fatalf("%s turn = %+v retries=%d, want one permanent %q failure", tc.name, result, retries, tc.wantError)
				}
			}
			if responses := f.Snapshot().Responses; len(responses) != 0 {
				t.Fatalf("%s turns reached /v1/responses %d times", tc.name, len(responses))
			}

			f.Enroll(chatgpt.StateActive) // external `mecatui providers login chatgpt` into the same root
			discoveryClock.Advance(time.Minute)
			built.Service.ListModels(ctx)
			if status := findProviderStatus(built.Service.ProviderStatuses(), providerChatGPT); status == nil || status.GetState() != statusOK {
				t.Fatalf("chatgpt provider_status after login = %v, want ok", status)
			}
			sess, err = built.Service.CreateSessionWithProvider(ctx, "", defaultLimits(), selector)
			if err != nil {
				t.Fatal(err)
			}
			run, err := built.Service.StartRun(ctx, sess.ID, "hello again")
			if err != nil {
				t.Fatal(err)
			}
			if result, _ := chatGPTRunResult(run); result.Text != "CHATGPT-DONE" {
				t.Fatalf("turn after re-login = %+v, want CHATGPT-DONE", result)
			}
		})
	}
}

// TestChatGPTBuildClosesTokenSource proves Built.Close releases the TokenSource
// store handle, and a failed Build or ResolveDeploymentDefault leaks none.
func TestChatGPTBuildClosesTokenSource(t *testing.T) {
	f := chatgpttest.New(t)
	f.Enroll(chatgpt.StateActive)
	ctx := context.Background()
	cfg := chatGPTConfig(f, Config{Workspace: t.TempDir(), NoSoul: true, DefaultProvider: providerChatGPT, envDetector: fakeEnv(nil)})
	built, err := buildIsolated(t, ctx, cfg)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	sess, err := built.Service.CreateSessionWithProvider(ctx, "", defaultLimits(), server.ProviderSelector{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := built.Service.StartRun(ctx, sess.ID, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if result, _ := chatGPTRunResult(run); result.Text != "CHATGPT-DONE" {
		t.Fatalf("result = %+v", result)
	}
	if n := openFDsUnder(t, f.Root); n == 0 {
		t.Fatal("TokenSource holds no store handle after a turn; the close assertion would be vacuous")
	}
	built.Close()
	if n := openFDsUnder(t, f.Root); n != 0 {
		t.Fatalf("open store descriptors after Built.Close = %d, want 0", n)
	}

	f.Set(func(k *chatgpttest.Knobs) { k.ModelsBody = `{"models":[]}` })
	if _, err := buildIsolated(t, ctx, cfg); err == nil {
		t.Fatal("Build succeeded with an empty entitlement inventory")
	}
	resolveCfg := cfg
	resolveCfg.DefaultModel = "gpt-5.4"
	if _, _, err := ResolveDeploymentDefault(ctx, resolveCfg); err != nil {
		t.Fatalf("ResolveDeploymentDefault: %v", err)
	}
	failResolveCfg := cfg
	failResolveCfg.DefaultProvider = "nonexistent-provider"
	failResolveCfg.DefaultModel = "gpt-5.4"
	if _, _, err := ResolveDeploymentDefault(ctx, failResolveCfg); err == nil {
		t.Fatal("ResolveDeploymentDefault succeeded for nonexistent provider")
	}
	if n := openFDsUnder(t, f.Root); n != 0 {
		t.Fatalf("open store descriptors after failed Build/ResolveDeploymentDefault = %d, want 0", n)
	}

	var nilReg *providerRegistry
	nilReg.Close()
	closed := 0
	spyReg := &providerRegistry{closers: []func(){func() { closed++ }}}
	spyReg.Close()
	spyReg.Close()
	if closed != 1 {
		t.Fatalf("providerRegistry.Close ran closer %d times, want 1", closed)
	}
}

// TestBuildIsolatedIgnoresAmbientChatGPTRegistration plants a real registration
// under the ambient XDG config root: without an explicit ChatGPTRoot (even when
// ConfigDir points at the parent directory), Build never discovers it.
func TestBuildIsolatedIgnoresAmbientChatGPTRegistration(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	f := chatgpttest.New(t)
	f.Root = filepath.Join(xdg, "mecatl", "chatgpt")
	f.Enroll(chatgpt.StateActive)
	if _, err := os.Stat(filepath.Join(f.Root, "registrations.json")); err != nil {
		t.Fatalf("ambient registration not planted: %v", err)
	}
	for name, configDir := range map[string]string{
		"ambient XDG":        "",
		"explicit ConfigDir": filepath.Join(xdg, "mecatl"),
	} {
		t.Run(name, func(t *testing.T) {
			f.Keyring.ResetCalls()
			built, err := buildIsolated(t, context.Background(), Config{
				Workspace: t.TempDir(), ConfigDir: configDir, NoSoul: true, chatGPTKeyring: f.Keyring, chatGPTTransport: f,
				envDetector:         fakeEnv(map[string]string{"OPENAI_API_KEY": "sk-api"}),
				liveModelHTTPClient: offlineHTTPClient(),
			})
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			defer built.Close()
			for _, m := range built.Service.ListModels(context.Background()) {
				if m.GetProviderId() == providerChatGPT {
					t.Fatal("ambient chatgpt registration leaked into an isolated Build")
				}
			}
			if f.Keyring.Calls() != 0 {
				t.Fatal("isolated Build reached the keyring")
			}
		})
	}
}
