//go:build kernel_live

package kernel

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

	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

type liveTarget struct {
	apiKey  string
	baseURL string
	model   string
	route   string
}

func resolveLiveTarget(t *testing.T) liveTarget {
	t.Helper()
	if os.Getenv("MECATL_KERNEL_LIVE") != "1" {
		t.Skip("skipping live kernel smoke test: set MECATL_KERNEL_LIVE=1 and build with -tags kernel_live to opt in")
	}

	var target liveTarget
	switch {
	case os.Getenv("OPENROUTER_API_KEY") != "":
		target = liveTarget{
			apiKey:  os.Getenv("OPENROUTER_API_KEY"),
			baseURL: "https://openrouter.ai/api/v1",
			model:   "openai/gpt-4.1-mini",
			route:   "openrouter",
		}
	case os.Getenv("OPENAI_API_KEY") != "":
		target = liveTarget{
			apiKey:  os.Getenv("OPENAI_API_KEY"),
			baseURL: "https://api.openai.com/v1",
			model:   "gpt-4.1-mini",
			route:   "openai",
		}
	default:
		t.Skip("skipping live kernel smoke test: set OPENROUTER_API_KEY or OPENAI_API_KEY")
	}

	if overrideURL := os.Getenv("MECATL_KERNEL_LIVE_BASE_URL"); overrideURL != "" {
		target.baseURL = overrideURL
	}
	if overrideModel := os.Getenv("MECATL_KERNEL_LIVE_MODEL"); overrideModel != "" {
		target.model = overrideModel
	}
	return target
}

func distinctiveKeySubstring(key string) string {
	if len(key) < 16 {
		return ""
	}
	// Take an interior 12-byte slice away from common key prefixes ("sk-", "sk-or-v1-").
	start := len(key) - 12
	return key[start:]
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
	target := resolveLiveTarget(t)
	keySubstr := distinctiveKeySubstring(target.apiKey)
	nonce := generateSmokeNonce(t)
	start := time.Now()
	t.Logf("live smoke: route=%s model=%s base_url=%s nonce=%s", target.route, target.model, target.baseURL, nonce)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.ResponseHeaderTimeout = 45 * time.Second
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectRefused
		},
	}
	defer httpClient.CloseIdleConnections()

	rec := newRecordingStore()
	mgr := newCompositionManager(t, rec)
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

	limits, sessPolicy, histPolicy := compositionPolicies()
	inv := New(
		WithAPIKey(target.apiKey),
		WithBaseURL(target.baseURL),
		WithSelectedRoute(target.route),
		WithHTTPClient(httpClient),
		WithMaxResponseBytes(1<<20),
	)
	exec := &codewordExecutor{nonce: nonce, maxCalls: 4}

	rt, sid, err := sessionruntime.Create(ctx, group, sessionruntime.Config{
		Session:       session.Config{Policy: sessPolicy, InstanceID: 1},
		History:       histPolicy,
		Clock:         wallClock{},
		CommitTimeout: 5 * time.Second,
		Invoker:       inv,
		ToolExecutor:  exec,
	})
	if err != nil {
		t.Fatalf("sessionruntime.Create: %v", err)
	}

	setupSession(ctx, t, rt, session.ModelBinding{
		Route: target.route,
		API:   API,
		Model: target.model,
		Settings: session.ModelSettings{
			MaxOutputTokens: new(int64(256)),
		},
	}, "You are running a kernel smoke test. Always call lookup_codeword before answering and include the exact codeword string returned by the tool in your final reply.", []session.ToolDefinition{{
		Name:           lookupToolName,
		Description:    "Look up the codeword for a given topic.",
		ArgumentSchema: []byte(lookupToolSchema),
	}})

	_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 256})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	var capturedProgress []sessionruntime.Event
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		for {
			ev, err := sub.Next(ctx)
			if err != nil {
				return
			}
			capturedProgress = append(capturedProgress, ev)
			logLiveEvent(t, start, ev)
			if ev.Kind == sessionruntime.EventRunEnded {
				return
			}
		}
	}()

	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{
			Text: new(`Call lookup_codeword with topic "kernel-smoke" and reply with the exact codeword returned.`),
		}}},
		MaxModelSteps: 4,
	})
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

	if res.ModelSteps < 2 || res.ModelSteps > 4 {
		t.Fatalf("ModelSteps = %d, want in [2, 4]", res.ModelSteps)
	}
	if exec.execCount.Load() < 1 || exec.execCount.Load() > 4 {
		t.Fatalf("tool execCount = %d, want in [1, 4]", exec.execCount.Load())
	}

	liveSnap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("rt.Snapshot: %v", err)
	}
	assertLastRunOutcome(t, liveSnap, session.RunEndedCompleted)

	// Verify final ModelResponse includes the runtime nonce, usage is non-empty,
	// and diagnostics do not contain credentials.
	var finalText strings.Builder
	var sawNonEmptyUsage bool
	var reqIDs []session.ModelRequestID
	var expectedCIDs []string
	for i := range liveSnap.RecordCount() {
		rv := liveSnap.RecordAt(i)
		if mr, ok := rv.ModelRequest(); ok {
			reqIDs = append(reqIDs, mr.ID())
			rebuilt, err := modelrequest.Reconstruct(liveSnap, mr.ID(), limits)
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
				if strings.Contains(diag, target.apiKey) || (keySubstr != "" && strings.Contains(diag, keySubstr)) {
					t.Fatal("credential leaked into ToolDisposition diagnostic")
				}
			}
		}
	}
	if !strings.Contains(finalText.String(), nonce) {
		t.Fatalf("final ModelResponse text %q does not contain runtime nonce %q", finalText.String(), nonce)
	}
	if !sawNonEmptyUsage {
		t.Fatal("expected non-empty UsageReport counters from live provider")
	}

	// Scan all stored CBOR bytes and captured Progress events for credential leakage.
	assertNoSecretInBytes(t, rec.allCommittedBytes(), target.apiKey, keySubstr, nonce)
	for i, ev := range capturedProgress {
		if ev.Kind == sessionruntime.EventModelProgress && ev.ModelProgress != nil {
			blob, _ := json.Marshal(ev.ModelProgress.Progress)
			s := string(blob)
			if strings.Contains(s, target.apiKey) || (keySubstr != "" && strings.Contains(s, keySubstr)) {
				t.Fatalf("credential leaked into captured Progress event %d", i)
			}
		}
	}

	// Shut down live manager and verify cold reconstruction without repeating effects.
	liveMgrShutDown = true
	if err := mgr.Shutdown(ctx); err != nil {
		t.Fatalf("live mgr.Shutdown: %v", err)
	}

	rec.readOnly.Store(true)
	writesBeforeCold := rec.writes.Load()
	coldInv := &failInvoker{}
	coldExec := &failExecutor{}

	coldMgr := newCompositionManager(t, rec)
	defer func() {
		if err := coldMgr.Shutdown(ctx); err != nil {
			t.Errorf("coldMgr.Shutdown: %v", err)
		}
	}()
	coldGroup, err := coldMgr.Load(ctx, gid)
	if err != nil {
		t.Fatalf("coldMgr.Load: %v", err)
	}
	coldRT, err := sessionruntime.Load(ctx, coldGroup, sid, sessionruntime.Config{
		Session:       session.Config{Policy: sessPolicy, InstanceID: 2},
		History:       histPolicy,
		Clock:         wallClock{},
		CommitTimeout: 5 * time.Second,
		Invoker:       coldInv,
		ToolExecutor:  coldExec,
	})
	if err != nil {
		t.Fatalf("sessionruntime.Load: %v", err)
	}
	coldSnap, err := coldRT.Snapshot()
	if err != nil {
		t.Fatalf("coldRT.Snapshot: %v", err)
	}
	if coldSnap.RecordCount() != liveSnap.RecordCount() {
		t.Fatalf("cold RecordCount = %d, want %d", coldSnap.RecordCount(), liveSnap.RecordCount())
	}

	rawGroupBackend, err := rec.resolve(ctx, gid)
	if err != nil {
		t.Fatalf("rec.resolve: %v", err)
	}
	coldHist, err := history.New(rawGroupBackend.Bind(groupstorage.Generation(0), sid.ResourceID()), histPolicy)
	if err != nil {
		t.Fatalf("history.New: %v", err)
	}
	if _, err := session.Load(ctx, coldHist, sid, session.Config{Policy: sessPolicy, InstanceID: 3}); err != nil {
		t.Fatalf("session.Load: %v", err)
	}

	for i, id := range reqIDs {
		rebuilt, err := modelrequest.Reconstruct(coldSnap, id, limits)
		if err != nil {
			t.Fatalf("cold Reconstruct(%d): %v", i, err)
		}
		if rebuilt.CID().String() != expectedCIDs[i] {
			t.Errorf("reconstructed request %d CID = %s, want %s", i, rebuilt.CID(), expectedCIDs[i])
		}
	}
	if coldInv.calls.Load() != 0 || coldExec.calls.Load() != 0 || rec.writes.Load() != writesBeforeCold {
		t.Fatalf("cold reconstruction repeated effects: inv=%d exec=%d writes=%d",
			coldInv.calls.Load(), coldExec.calls.Load(), rec.writes.Load()-writesBeforeCold)
	}
	t.Logf("+[%s] cold reconstruction verified: records=%d reconstructed_requests=%d writes=0 invoker_calls=0 tool_calls=0",
		time.Since(start).Round(time.Millisecond), coldSnap.RecordCount(), len(reqIDs))
}

func logLiveEvent(t *testing.T, start time.Time, ev sessionruntime.Event) {
	t.Helper()
	elapsed := time.Since(start).Round(time.Millisecond)
	switch ev.Kind {
	case sessionruntime.EventRunStage:
		if ev.RunStage != nil {
			t.Logf("+[%s] stage: %s", elapsed, ev.RunStage.Stage)
		}
	case sessionruntime.EventModelProgress:
		logModelProgressEvent(t, elapsed, ev.ModelProgress)
	case sessionruntime.EventCommitted:
		if ev.Committed == nil {
			return
		}
		recs, err := ev.Committed.Snapshot.RecordsBetween(ev.Committed.PrevHead, ev.Committed.Snapshot.Head())
		if err != nil {
			t.Logf("+[%s] committed (%s): RecordsBetween error: %v", elapsed, ev.Committed.Source, err)
			return
		}
		for rv := range recs {
			logCommittedRecord(t, elapsed, rv)
		}
	case sessionruntime.EventRunEnded:
		if ev.RunEnded != nil {
			t.Logf("+[%s] run-ended: steps=%d tools=%d err=%v", elapsed, ev.RunEnded.Result.ModelSteps, ev.RunEnded.Result.ToolCalls, ev.RunEnded.Err)
		}
	default:
		t.Logf("+[%s] event: %s", elapsed, ev.Kind)
	}
}

func logModelProgressEvent(t *testing.T, elapsed time.Duration, mp *sessionruntime.ModelProgressEvent) {
	t.Helper()
	if mp == nil {
		return
	}
	p := mp.Progress
	switch {
	case p.ContentDelta != nil:
		d := p.ContentDelta
		t.Logf("+[%s] stream [item=%d part=%d %s]: %q", elapsed, d.ItemIndex, d.PartIndex, d.Kind, d.Text)
	case p.CallDelta != nil:
		d := p.CallDelta
		t.Logf("+[%s] stream [item=%d call]: id=%q name=%q args=%q", elapsed, d.ItemIndex, d.ProviderCallID, d.Name, string(d.Arguments))
	case p.UsageSnapshot != nil:
		t.Logf("+[%s] stream [usage]: %s", elapsed, formatUsageReport(*p.UsageSnapshot))
	case p.Status != nil:
		s := p.Status
		next := "-"
		if !s.NextAttemptAt.IsZero() {
			next = s.NextAttemptAt.Format(time.RFC3339)
		}
		t.Logf("+[%s] stream [status]: phase=%s attempt=%d/%d class=%s http=%d transport=%s next=%s summary=%q",
			elapsed, s.Phase, s.Attempt, s.MaxAttempts, s.FailureClass, s.HTTPStatus, s.TransportKind, next, s.Summary)
	}
}

func logCommittedRecord(t *testing.T, elapsed time.Duration, rv session.RecordView) {
	t.Helper()
	if ui, ok := rv.UserInput(); ok {
		var parts []string
		for i := range ui.Parts().Len() {
			if txt, ok := ui.Parts().At(i).Text(); ok {
				parts = append(parts, txt)
			}
		}
		t.Logf("+[%s] commit UserInput: %q", elapsed, strings.Join(parts, ""))
	} else if _, ok := rv.RunStarted(); ok {
		t.Logf("+[%s] commit RunStarted", elapsed)
	} else if mr, ok := rv.ModelRequest(); ok {
		t.Logf("+[%s] commit ModelRequest: id=%v", elapsed, mr.ID())
	} else if resp, ok := rv.ModelResponse(); ok {
		logModelResponseRecord(t, elapsed, resp)
	} else if fail, ok := rv.InvocationFailure(); ok {
		expl, _ := fail.Explanation()
		t.Logf("+[%s] commit InvocationFailure: class=%s explanation=%q", elapsed, fail.Class(), expl)
	} else if inv, ok := rv.ToolInvocation(); ok {
		t.Logf("+[%s] commit ToolInvocation: name=%q", elapsed, inv.Name())
	} else if disp, ok := rv.ToolDisposition(); ok {
		logToolDispositionRecord(t, elapsed, disp)
	} else if u, ok := rv.Usage(); ok {
		t.Logf("+[%s] commit Usage: %s", elapsed, formatUsageReport(u.Report().MutableClone()))
	} else if re, ok := rv.RunEnded(); ok {
		t.Logf("+[%s] commit RunEnded: reason=%s", elapsed, re.Reason())
	} else {
		t.Logf("+[%s] commit %s", elapsed, rv.Kind())
	}
}

func logModelResponseRecord(t *testing.T, elapsed time.Duration, resp session.ModelResponseView) {
	t.Helper()
	stop, _ := resp.ProviderStopReason()
	t.Logf("+[%s] commit ModelResponse: terminal=%s stop=%q items=%d", elapsed, resp.Terminal(), stop, resp.Items().Len())
	for i := range resp.Items().Len() {
		item := resp.Items().At(i)
		if content, ok := item.Content(); ok {
			var parts []string
			for j := range content.Parts().Len() {
				if txt, ok := content.Parts().At(j).Text(); ok {
					parts = append(parts, txt)
				}
			}
			t.Logf("+[%s]   item[%d] %s: %q", elapsed, i, content.Kind(), strings.Join(parts, ""))
		} else if call, ok := item.Call(); ok {
			t.Logf("+[%s]   item[%d] call: id=%q name=%q args=%s", elapsed, i, call.ProviderCallID(), call.Name(), string(call.Arguments().Copy()))
		}
	}
}

func logToolDispositionRecord(t *testing.T, elapsed time.Duration, disp session.ToolDispositionView) {
	t.Helper()
	if ret, ok := disp.Returned(); ok {
		var parts []string
		for i := range ret.Output().Parts().Len() {
			if cp, ok := ret.Output().Parts().At(i).Content(); ok {
				if txt, ok := cp.Text(); ok {
					parts = append(parts, txt)
				}
			}
		}
		t.Logf("+[%s] commit ToolDisposition: returned(%s) output=%q", elapsed, ret.Status(), strings.Join(parts, ""))
	} else if _, ok := disp.NotInvoked(); ok {
		t.Logf("+[%s] commit ToolDisposition: not-invoked", elapsed)
	} else if _, ok := disp.Indeterminate(); ok {
		t.Logf("+[%s] commit ToolDisposition: indeterminate", elapsed)
	}
}

func formatUsageReport(r session.UsageReport) string {
	if len(r.Buckets) == 0 {
		return "empty"
	}
	parts := make([]string, 0, len(r.Buckets))
	for _, b := range r.Buckets {
		var fields []string
		if b.SelectedRoute != nil {
			fields = append(fields, "route="+*b.SelectedRoute)
		}
		if b.SelectedModel != nil {
			fields = append(fields, "model="+*b.SelectedModel)
		}
		if b.Counters.Input != nil {
			fields = append(fields, fmt.Sprintf("in=%d", *b.Counters.Input))
		}
		if b.Counters.Output != nil {
			fields = append(fields, fmt.Sprintf("out=%d", *b.Counters.Output))
		}
		if b.Counters.CacheRead != nil {
			fields = append(fields, fmt.Sprintf("cache_read=%d", *b.Counters.CacheRead))
		}
		if b.Counters.CacheWrite != nil {
			fields = append(fields, fmt.Sprintf("cache_write=%d", *b.Counters.CacheWrite))
		}
		if b.Counters.Reasoning != nil {
			fields = append(fields, fmt.Sprintf("reasoning=%d", *b.Counters.Reasoning))
		}
		parts = append(parts, strings.Join(fields, " "))
	}
	return strings.Join(parts, "; ")
}
