//go:build kernel_live

package anthropic

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/groupstorage"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessiondebug"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

const (
	liveTargetAnthropic  = "anthropic"
	liveTargetOpenRouter = "openrouter"
	liveTargetCustom     = "custom"
)

type liveTarget struct {
	name    string
	apiKey  string
	baseURL string
	model   string
	route   string
}

func anthropicLiveTarget(key string) liveTarget {
	return liveTarget{
		name:    liveTargetAnthropic,
		apiKey:  key,
		baseURL: "https://api.anthropic.com",
		model:   "claude-haiku-4-5",
		route:   liveTargetAnthropic,
	}
}

func openRouterLiveTarget(key string) liveTarget {
	return liveTarget{
		name:    liveTargetOpenRouter,
		apiKey:  key,
		baseURL: "https://openrouter.ai/api",
		model:   "anthropic/claude-haiku-4-5",
		route:   liveTargetOpenRouter,
	}
}

// resolveLiveTargets reads the live-smoke environment. An explicit
// MECATL_KERNEL_LIVE_TARGET yields exactly that target or an error naming what
// is missing. Without it, every configured provider key yields one target in
// the fixed order anthropic, openrouter; no keys yields no targets (skip). An
// unset target with MECATL_KERNEL_LIVE_API_KEY set is an error, since that key
// only applies to the custom target.
// MECATL_KERNEL_LIVE_BASE_URL and MECATL_KERNEL_LIVE_MODEL override the
// defaults only for a single target, so one provider's URL is never paired
// with another provider's key.
func resolveLiveTargets() ([]liveTarget, error) {
	baseURL := os.Getenv("MECATL_KERNEL_LIVE_BASE_URL")
	model := os.Getenv("MECATL_KERNEL_LIVE_MODEL")

	var targets []liveTarget
	switch explicit := os.Getenv("MECATL_KERNEL_LIVE_TARGET"); explicit {
	case liveTargetAnthropic:
		key := os.Getenv("ANTHROPIC_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("MECATL_KERNEL_LIVE_TARGET=%s requires ANTHROPIC_API_KEY", explicit)
		}
		targets = []liveTarget{anthropicLiveTarget(key)}
	case liveTargetOpenRouter:
		key := os.Getenv("OPENROUTER_API_KEY")
		if key == "" {
			return nil, fmt.Errorf("MECATL_KERNEL_LIVE_TARGET=%s requires OPENROUTER_API_KEY", explicit)
		}
		targets = []liveTarget{openRouterLiveTarget(key)}
	case liveTargetCustom:
		key := os.Getenv("MECATL_KERNEL_LIVE_API_KEY")
		var missing []string
		for _, v := range []struct{ name, val string }{
			{"MECATL_KERNEL_LIVE_API_KEY", key},
			{"MECATL_KERNEL_LIVE_BASE_URL", baseURL},
			{"MECATL_KERNEL_LIVE_MODEL", model},
		} {
			if v.val == "" {
				missing = append(missing, v.name)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("MECATL_KERNEL_LIVE_TARGET=%s requires %s", explicit, strings.Join(missing, ", "))
		}
		return []liveTarget{{name: liveTargetCustom, apiKey: key, baseURL: baseURL, model: model, route: liveTargetCustom}}, nil
	case "":
		if os.Getenv("MECATL_KERNEL_LIVE_API_KEY") != "" {
			return nil, fmt.Errorf("MECATL_KERNEL_LIVE_API_KEY requires MECATL_KERNEL_LIVE_TARGET=%s", liveTargetCustom)
		}
		if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
			targets = append(targets, anthropicLiveTarget(key))
		}
		if key := os.Getenv("OPENROUTER_API_KEY"); key != "" {
			targets = append(targets, openRouterLiveTarget(key))
		}
		if len(targets) > 1 && (baseURL != "" || model != "") {
			return nil, fmt.Errorf("MECATL_KERNEL_LIVE_BASE_URL/MECATL_KERNEL_LIVE_MODEL apply to one target but %d keys are set; set MECATL_KERNEL_LIVE_TARGET to one of %s, %s, %s",
				len(targets), liveTargetAnthropic, liveTargetOpenRouter, liveTargetCustom)
		}
	default:
		return nil, fmt.Errorf("invalid MECATL_KERNEL_LIVE_TARGET %q: allowed values are %s, %s, %s",
			explicit, liveTargetAnthropic, liveTargetOpenRouter, liveTargetCustom)
	}

	for i := range targets {
		if baseURL != "" {
			targets[i].baseURL = baseURL
		}
		if model != "" {
			targets[i].model = model
		}
	}
	return targets, nil
}

func distinctiveKeySubstring(key string) string {
	if len(key) < 16 {
		return ""
	}
	// The trailing 12 bytes sit away from common key prefixes ("sk-ant-", "sk-or-v1-").
	return key[len(key)-12:]
}

func generateSmokeNonce(t *testing.T) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return "KRNL-" + strings.ToUpper(hex.EncodeToString(buf[:]))
}

func TestLiveSmoke(t *testing.T) {
	if os.Getenv("MECATL_KERNEL_LIVE") != "1" {
		t.Skip("skipping live kernel smoke test: set MECATL_KERNEL_LIVE=1 and build with -tags kernel_live to opt in")
	}
	targets, err := resolveLiveTargets()
	if err != nil {
		t.Fatalf("live smoke configuration: %v", err)
	}
	if len(targets) == 0 {
		t.Skip("skipping live kernel smoke test: set ANTHROPIC_API_KEY, OPENROUTER_API_KEY, or MECATL_KERNEL_LIVE_TARGET=custom with MECATL_KERNEL_LIVE_API_KEY, MECATL_KERNEL_LIVE_BASE_URL, and MECATL_KERNEL_LIVE_MODEL")
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) { runLiveSmoke(t, target) })
	}
}

func runLiveSmoke(t *testing.T, target liveTarget) {
	keySubstr := distinctiveKeySubstring(target.apiKey)
	needles := []string{target.apiKey}
	if keySubstr != "" {
		needles = append(needles, keySubstr)
	}
	nonce := generateSmokeNonce(t)
	start := time.Now()
	t.Logf("live smoke: route=%s model=%s base_url=%s nonce=%s", target.route, target.model, target.baseURL, nonce)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// No Client.Timeout: it would bound the whole streamed body; ctx owns the
	// overall deadline.
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.ResponseHeaderTimeout = 45 * time.Second
	httpClient := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return providerhttp.ErrRedirectRefused
		},
	}
	defer httpClient.CloseIdleConnections()

	rec := runtimetest.NewRecordingStore(nil)
	mgr := runtimetest.NewManager(t, rec, nil)
	liveMgrShutDown := false
	defer func() {
		if !liveMgrShutDown {
			_ = mgr.Shutdown(context.Background())
		}
	}()
	gid := groupid.NewGroupID()
	group, err := mgr.Load(ctx, gid)
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}

	policies := runtimetest.DefaultPolicies()
	inv, err := New(
		WithAPIKey(target.apiKey),
		WithBaseURL(target.baseURL),
		WithHTTPClient(httpClient),
		WithMaxResponseBytes(1<<20),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	exec := &codewordExecutor{nonce: nonce}

	rt, sid := runtimetest.CreateRuntime(t, ctx, group, sessionruntime.Config{
		Session:           session.Config{Policy: policies.Session, InstanceID: 1},
		History:           policies.History,
		CommitTimeout:     5 * time.Second,
		SettlementTimeout: 30 * time.Second,
		Invoker:           inv,
		ToolExecutor:      exec,
	})

	binding := session.ModelBinding{
		Route:     target.route,
		APIFlavor: APIFlavor,
		Model:     target.model,
		Settings:  session.ModelSettings{MaxOutputTokens: new(int64(256))},
	}
	if _, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(binding); err != nil {
			return err
		}
		if err := a.ReplaceRootInstructions(session.RootInstructions{Blocks: []session.InstructionBlock{{
			Key:    "harness/live-smoke",
			Parts:  []session.ContentPart{{Text: new("You are running a kernel smoke test. Always call lookup_codeword before answering and include the exact codeword string returned by the tool in your final reply.")}},
			Source: session.ContentSource{Description: "live smoke instructions"},
		}}}); err != nil {
			return err
		}
		return a.ReplaceToolCatalog(session.ToolCatalog{Tools: lookupTools()})
	}); err != nil {
		t.Fatalf("session setup Commit: %v", err)
	}

	_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 256})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	var capturedProgress []sessionruntime.Event
	var rendered [][]byte
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		for {
			ev, err := sub.Next(ctx)
			if err != nil {
				return
			}
			capturedProgress = append(capturedProgress, ev)
			// The renderer is deterministic and timestamp-free; the elapsed
			// prefix is added here.
			// Never echo a line that matches a secret.
			line := sessiondebug.Renderer{}.Event(ev)
			rendered = append(rendered, []byte(line))
			if runtimetest.ContainsSecret([]byte(line), needles...) {
				t.Logf("[%5.1fs] <redacted: secret needle detected>", time.Since(start).Seconds())
			} else {
				t.Logf("[%5.1fs] %s", time.Since(start).Seconds(), line)
			}
			if ev.Kind == sessionruntime.EventRunEnded {
				return
			}
		}
	}()
	// Ensure the goroutine stops before the test returns, even on Fatal.
	defer func() {
		cancel()
		sub.Close()
		<-subDone
	}()

	// Thinking is not requested, but selecting this adapter's private
	// envelopes lets any thinking block a live model emits replay on Turn 2.
	run, err := rt.StartRun(userRun(
		`Call lookup_codeword with topic "kernel-smoke" and reply with the exact codeword returned.`,
		privateReplayParams(binding), 4))
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Wire the 60s wall-clock deadline to run.Cancel() so an overdue live call
	// stops cleanly through the runtime cancellation seam.
	stopCancel := context.AfterFunc(ctx, func() { _ = run.Cancel() })
	defer stopCancel()

	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatalf("run.Wait: %v", err)
	}
	<-subDone
	sub.Close()

	if res.Turns < 2 || res.Turns > 4 {
		t.Fatalf("Turns = %d, want in [2, 4]", res.Turns)
	}
	if n := exec.execCount.Load(); n < 1 || n > 4 {
		t.Fatalf("tool execCount = %d, want in [1, 4]", n)
	}

	liveSnap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("rt.Snapshot: %v", err)
	}
	if end := runtimetest.LastRunEnded(t, liveSnap); end.Reason() != session.RunEndedCompleted {
		t.Fatalf("last run ended with %q, want %q", end.Reason(), session.RunEndedCompleted)
	}

	// The final ModelResponse must carry the runtime nonce and usage must be
	// non-empty.
	var finalText strings.Builder
	var sawNonEmptyUsage bool
	var reqIDs []session.ModelRequestID
	var expectedCIDs []string
	var diagBlobs [][]byte
	for i := range liveSnap.RecordCount() {
		rv := liveSnap.RecordAt(i)
		if mr, ok := rv.ModelRequest(); ok {
			reqIDs = append(reqIDs, mr.ID())
			rebuilt, err := modelrequest.Reconstruct(liveSnap, mr.ID(), policies.Limits)
			if err != nil {
				t.Fatalf("live Reconstruct: %v", err)
			}
			expectedCIDs = append(expectedCIDs, rebuilt.CID().String())
		}
		if resp, ok := rv.ModelResponse(); ok {
			finalText.Reset()
			for j := range resp.Items().Len() {
				if content, ok := resp.Items().At(j).Content(); ok && content.Kind() == session.ResponseContentOutput {
					for k := range content.Parts().Len() {
						if txt, ok := content.Parts().At(k).Text(); ok {
							finalText.WriteString(txt)
						}
					}
				}
			}
		}
		if u, ok := rv.Usage(); ok {
			buckets := u.Report().Buckets()
			for j := range buckets.Len() {
				c := buckets.At(j).Counters()
				if _, ok := c.Input(); ok {
					sawNonEmptyUsage = true
				}
				if _, ok := c.Output(); ok {
					sawNonEmptyUsage = true
				}
			}
		}
		if disp, ok := rv.ToolDisposition(); ok {
			if diag, ok := disp.Diagnostic(); ok {
				diagBlobs = append(diagBlobs, []byte(diag))
			}
		}
	}
	if !strings.Contains(finalText.String(), nonce) {
		t.Fatalf("final ModelResponse text %q does not contain runtime nonce %q", finalText.String(), nonce)
	}
	if !sawNonEmptyUsage {
		t.Fatal("expected non-empty UsageReport counters from live provider")
	}

	// Scan persisted CBOR, progress payloads, rendered events, and tool
	// diagnostics for the credential.
	runtimetest.AssertNoSecrets(t, "committed CBOR", rec.AllCommittedBytes(), nonce, needles...)
	var progressBlobs [][]byte
	for _, ev := range capturedProgress {
		if ev.Kind == sessionruntime.EventModelProgress && ev.ModelProgress != nil {
			blob, err := json.Marshal(ev.ModelProgress.Progress)
			if err != nil {
				t.Fatalf("marshal progress: %v", err)
			}
			progressBlobs = append(progressBlobs, blob)
		}
	}
	runtimetest.AssertNoSecrets(t, "progress events", progressBlobs, "", needles...)
	runtimetest.AssertNoSecrets(t, "rendered events", rendered, "", needles...)
	if len(diagBlobs) > 0 {
		runtimetest.AssertNoSecrets(t, "tool diagnostics", diagBlobs, "", needles...)
	}

	// Shut down the live manager and verify cold reconstruction without
	// repeating effects.
	liveMgrShutDown = true
	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("live mgr.Shutdown: %v", err)
	}

	rec.SetReadOnly(true)
	writesBeforeCold := rec.AttemptCount()
	coldInv := &runtimetest.FailInvoker{}
	coldExec := &runtimetest.FailExecutor{}

	coldMgr := runtimetest.NewManager(t, rec, nil)
	defer func() {
		if err := coldMgr.Shutdown(ctx); err != nil {
			t.Errorf("coldMgr.Shutdown: %v", err)
		}
	}()
	coldGroup, err := coldMgr.Load(ctx, gid)
	if err != nil {
		t.Fatalf("coldMgr.Load: %v", err)
	}
	coldRT := runtimetest.LoadRuntime(t, ctx, coldGroup, sid, sessionruntime.Config{
		Session:           session.Config{Policy: policies.Session, InstanceID: 2},
		History:           policies.History,
		CommitTimeout:     5 * time.Second,
		SettlementTimeout: 30 * time.Second,
		Invoker:           coldInv,
		ToolExecutor:      coldExec,
	})
	coldSnap, err := coldRT.Snapshot()
	if err != nil {
		t.Fatalf("coldRT.Snapshot: %v", err)
	}
	if coldSnap.RecordCount() != liveSnap.RecordCount() {
		t.Fatalf("cold RecordCount = %d, want %d", coldSnap.RecordCount(), liveSnap.RecordCount())
	}

	rawGroupBackend, err := rec.Resolve(ctx, gid)
	if err != nil {
		t.Fatalf("rec.Resolve: %v", err)
	}
	coldHist, err := history.New(rawGroupBackend.Bind(groupstorage.Generation(0), sid.ResourceID()), policies.History)
	if err != nil {
		t.Fatalf("history.New: %v", err)
	}
	if _, err := session.Load(ctx, coldHist, sid, session.Config{Policy: policies.Session, InstanceID: 3}); err != nil {
		t.Fatalf("session.Load: %v", err)
	}

	for i, id := range reqIDs {
		rebuilt, err := modelrequest.Reconstruct(coldSnap, id, policies.Limits)
		if err != nil {
			t.Fatalf("cold Reconstruct(%d): %v", i, err)
		}
		if rebuilt.CID().String() != expectedCIDs[i] {
			t.Errorf("reconstructed request %d CID = %s, want %s", i, rebuilt.CID(), expectedCIDs[i])
		}
	}
	if coldInv.Calls() != 0 || coldExec.Calls() != 0 || rec.AttemptCount() != writesBeforeCold {
		t.Fatalf("cold reconstruction repeated effects: inv=%d exec=%d writes=%d",
			coldInv.Calls(), coldExec.Calls(), rec.AttemptCount()-writesBeforeCold)
	}
	t.Logf("+[%s] cold reconstruction verified: records=%d reconstructed_requests=%d writes=0 invoker_calls=0 tool_calls=0",
		time.Since(start).Round(time.Millisecond), coldSnap.RecordCount(), len(reqIDs))
}

// TestResolveLiveTargets is offline: it only reads the environment.
func TestResolveLiveTargets(t *testing.T) {
	const (
		anthropicKey  = "sk-ant-test-anthropic-key-0001"
		openRouterKey = "sk-or-v1-test-openrouter-key-0002"
		customKey     = "custom-test-key-0003"
	)
	setEnv := func(t *testing.T, env map[string]string) {
		t.Helper()
		for _, k := range []string{
			"MECATL_KERNEL_LIVE_TARGET", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY",
			"MECATL_KERNEL_LIVE_API_KEY", "MECATL_KERNEL_LIVE_BASE_URL", "MECATL_KERNEL_LIVE_MODEL",
		} {
			t.Setenv(k, env[k])
		}
	}

	tests := []struct {
		name    string
		env     map[string]string
		want    []liveTarget
		wantErr []string // substrings the error must contain; nil means no error
	}{
		{
			name: "explicit anthropic",
			env:  map[string]string{"MECATL_KERNEL_LIVE_TARGET": "anthropic", "ANTHROPIC_API_KEY": anthropicKey, "OPENROUTER_API_KEY": openRouterKey},
			want: []liveTarget{anthropicLiveTarget(anthropicKey)},
		},
		{
			name:    "explicit anthropic missing key",
			env:     map[string]string{"MECATL_KERNEL_LIVE_TARGET": "anthropic", "OPENROUTER_API_KEY": openRouterKey},
			wantErr: []string{"ANTHROPIC_API_KEY"},
		},
		{
			name: "explicit anthropic overrides",
			env: map[string]string{
				"MECATL_KERNEL_LIVE_TARGET": "anthropic", "ANTHROPIC_API_KEY": anthropicKey,
				"MECATL_KERNEL_LIVE_BASE_URL": "https://proxy.example.test", "MECATL_KERNEL_LIVE_MODEL": "claude-test",
			},
			want: []liveTarget{{name: "anthropic", apiKey: anthropicKey, baseURL: "https://proxy.example.test", model: "claude-test", route: "anthropic"}},
		},
		{
			name: "explicit openrouter",
			env:  map[string]string{"MECATL_KERNEL_LIVE_TARGET": "openrouter", "ANTHROPIC_API_KEY": anthropicKey, "OPENROUTER_API_KEY": openRouterKey},
			want: []liveTarget{openRouterLiveTarget(openRouterKey)},
		},
		{
			name:    "explicit openrouter missing key",
			env:     map[string]string{"MECATL_KERNEL_LIVE_TARGET": "openrouter", "ANTHROPIC_API_KEY": anthropicKey},
			wantErr: []string{"OPENROUTER_API_KEY"},
		},
		{
			name: "custom complete",
			env: map[string]string{
				"MECATL_KERNEL_LIVE_TARGET": "custom", "MECATL_KERNEL_LIVE_API_KEY": customKey,
				"MECATL_KERNEL_LIVE_BASE_URL": "https://gw.example.test", "MECATL_KERNEL_LIVE_MODEL": "gw/model",
			},
			want: []liveTarget{{name: "custom", apiKey: customKey, baseURL: "https://gw.example.test", model: "gw/model", route: "custom"}},
		},
		{
			name:    "custom missing everything",
			env:     map[string]string{"MECATL_KERNEL_LIVE_TARGET": "custom"},
			wantErr: []string{"MECATL_KERNEL_LIVE_API_KEY", "MECATL_KERNEL_LIVE_BASE_URL", "MECATL_KERNEL_LIVE_MODEL"},
		},
		{
			name:    "custom missing model",
			env:     map[string]string{"MECATL_KERNEL_LIVE_TARGET": "custom", "MECATL_KERNEL_LIVE_API_KEY": customKey, "MECATL_KERNEL_LIVE_BASE_URL": "https://gw.example.test"},
			wantErr: []string{"MECATL_KERNEL_LIVE_MODEL"},
		},
		{
			name:    "bogus target",
			env:     map[string]string{"MECATL_KERNEL_LIVE_TARGET": "bogus", "ANTHROPIC_API_KEY": anthropicKey},
			wantErr: []string{`"bogus"`, "anthropic", "openrouter", "custom"},
		},
		{
			name: "unset both keys",
			env:  map[string]string{"ANTHROPIC_API_KEY": anthropicKey, "OPENROUTER_API_KEY": openRouterKey},
			want: []liveTarget{anthropicLiveTarget(anthropicKey), openRouterLiveTarget(openRouterKey)},
		},
		{
			name: "unset anthropic only",
			env:  map[string]string{"ANTHROPIC_API_KEY": anthropicKey},
			want: []liveTarget{anthropicLiveTarget(anthropicKey)},
		},
		{
			name: "unset openrouter only",
			env:  map[string]string{"OPENROUTER_API_KEY": openRouterKey},
			want: []liveTarget{openRouterLiveTarget(openRouterKey)},
		},
		{
			name: "unset single key honors overrides",
			env:  map[string]string{"OPENROUTER_API_KEY": openRouterKey, "MECATL_KERNEL_LIVE_MODEL": "anthropic/claude-test"},
			want: []liveTarget{{name: "openrouter", apiKey: openRouterKey, baseURL: "https://openrouter.ai/api", model: "anthropic/claude-test", route: "openrouter"}},
		},
		{
			name:    "unset both keys with override requires explicit target",
			env:     map[string]string{"ANTHROPIC_API_KEY": anthropicKey, "OPENROUTER_API_KEY": openRouterKey, "MECATL_KERNEL_LIVE_BASE_URL": "https://gw.example.test"},
			wantErr: []string{"MECATL_KERNEL_LIVE_TARGET"},
		},
		{
			name:    "unset target with custom key requires custom target",
			env:     map[string]string{"MECATL_KERNEL_LIVE_API_KEY": customKey},
			wantErr: []string{"MECATL_KERNEL_LIVE_API_KEY", "MECATL_KERNEL_LIVE_TARGET=custom"},
		},
		{
			name:    "unset target with custom and anthropic keys requires custom target",
			env:     map[string]string{"MECATL_KERNEL_LIVE_API_KEY": customKey, "ANTHROPIC_API_KEY": anthropicKey},
			wantErr: []string{"MECATL_KERNEL_LIVE_API_KEY", "MECATL_KERNEL_LIVE_TARGET=custom"},
		},
		{
			name: "explicit anthropic ignores ambient custom key",
			env:  map[string]string{"MECATL_KERNEL_LIVE_TARGET": "anthropic", "ANTHROPIC_API_KEY": anthropicKey, "MECATL_KERNEL_LIVE_API_KEY": customKey},
			want: []liveTarget{anthropicLiveTarget(anthropicKey)},
		},
		{
			name: "unset no keys",
			env:  map[string]string{},
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			got, err := resolveLiveTargets()
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("resolveLiveTargets() = %+v, want error", got)
				}
				for _, sub := range tc.wantErr {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q does not contain %q", err, sub)
					}
				}
				for _, secret := range []string{anthropicKey, openRouterKey, customKey} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error %q leaks a credential", err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveLiveTargets() error = %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("resolveLiveTargets() = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("target %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
