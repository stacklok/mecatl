package sessionruntime_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func TestProvisionalInvocationClone(t *testing.T) {
	if got := (sessionruntime.ProvisionalInvocation{}).Clone(); !reflect.DeepEqual(got, sessionruntime.ProvisionalInvocation{}) {
		t.Fatalf("zero Clone() = %+v", got)
	}
	run := new(sessionruntime.Run)
	nextAt := time.Date(2026, 12, 19, 12, 0, 5, 0, time.UTC)
	orig := sessionruntime.ProvisionalInvocation{
		Run: run,
		Items: []sessionruntime.ProvisionalItem{
			{ItemIndex: 0, Content: &sessionruntime.ProvisionalContent{Kind: session.ResponseContentOutput, Parts: []sessionruntime.ProvisionalTextPart{{PartIndex: 0, Text: "hello"}}}},
			{ItemIndex: 2, Call: &sessionruntime.ProvisionalCall{ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a":1}`)}},
		},
		Usage: usageReport(),
		Status: &modelexec.InvocationStatus{
			Phase:         modelexec.InvocationStatusWaitingRetry,
			Attempt:       2,
			MaxAttempts:   4,
			NextAttemptAt: nextAt,
			FailureClass:  session.InvocationFailureRateLimit,
			HTTPStatus:    429,
			TransportKind: modelexec.TransportFailureConnectionReset,
			Summary:       "backing off",
		},
		Truncated: true,
	}
	want := sessionruntime.ProvisionalInvocation{
		Run: run,
		Items: []sessionruntime.ProvisionalItem{
			{ItemIndex: 0, Content: &sessionruntime.ProvisionalContent{Kind: session.ResponseContentOutput, Parts: []sessionruntime.ProvisionalTextPart{{PartIndex: 0, Text: "hello"}}}},
			{ItemIndex: 2, Call: &sessionruntime.ProvisionalCall{ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a":1}`)}},
		},
		Usage: usageReport(),
		Status: &modelexec.InvocationStatus{
			Phase:         modelexec.InvocationStatusWaitingRetry,
			Attempt:       2,
			MaxAttempts:   4,
			NextAttemptAt: nextAt,
			FailureClass:  session.InvocationFailureRateLimit,
			HTTPStatus:    429,
			TransportKind: modelexec.TransportFailureConnectionReset,
			Summary:       "backing off",
		},
		Truncated: true,
	}
	c := orig.Clone()
	if !sameProvisional(c, want) {
		t.Fatalf("Clone() = %+v, want %+v", c, want)
	}
	if c.Status == orig.Status {
		t.Fatal("Clone() aliased Status pointer")
	}
	mutateProvisional(&c)
	if !sameProvisional(orig, want) {
		t.Fatalf("mutating the clone changed the original: %+v", orig)
	}
}

// sameProvisional compares usage and status by value and everything else deeply.
func sameProvisional(a, b sessionruntime.ProvisionalInvocation) bool {
	if (a.Usage == nil) != (b.Usage == nil) || (a.Usage != nil && !a.Usage.Equal(*b.Usage)) {
		return false
	}
	if (a.Status == nil) != (b.Status == nil) || (a.Status != nil && !a.Status.Equal(*b.Status)) {
		return false
	}
	a.Usage, b.Usage = nil, nil
	a.Status, b.Status = nil, nil
	return reflect.DeepEqual(a, b)
}

// mutateProvisional rewrites every mutable field of p in place, including
// shared backing a shallow copy would alias.
func mutateProvisional(p *sessionruntime.ProvisionalInvocation) {
	for i := range p.Items {
		if c := p.Items[i].Content; c != nil {
			c.Kind = session.ResponseContentRefusal
			for j := range c.Parts {
				c.Parts[j].Text = "mutated"
			}
		}
		if c := p.Items[i].Call; c != nil {
			c.Name = "mutated"
			for j := range c.Arguments {
				c.Arguments[j] = 'X'
			}
		}
	}
	if u := p.Usage; u != nil {
		*u.Buckets[0].Counters.Input = -1
		*u.Buckets[0].SelectedModel = "mutated"
		u.Buckets[0].SelectedRoute = nil
	}
	if s := p.Status; s != nil {
		s.Phase = modelexec.InvocationStatusWaitingUpstream
		s.Summary = "mutated"
	}
	if len(p.Items) > 0 {
		p.Items[0] = sessionruntime.ProvisionalItem{ItemIndex: 99}
	}
}

func TestCallDeltaIsDisplayOnly(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	run := startRun(t, p.rt, userRun("hello"))
	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "call-1", Name: "write", Arguments: []byte(`{"path":`)}})
	sc.emit(t, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, Arguments: []byte(`"a"}`)}})
	st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.Provisional == nil || len(st.Provisional.Items) != 1 {
		t.Fatalf("Provisional = %+v", st.Provisional)
	}
	if c := st.Provisional.Items[0].Call; c == nil || c.ProviderCallID != "call-1" || c.Name != "write" || string(c.Arguments) != `{"path":"a"}` {
		t.Fatalf("provisional call = %+v", c)
	}
	// The committed response has no calls: streamed calls grant nothing.
	sc.finish(t, modelexec.Outcome{Response: textResponse("no tools")}, nil)
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted || len(res.RequestedCalls) != 0 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	s := p.loaded(t, p.sid)
	if c := countRecords(s); c.dispositions != 0 || c.responses != 1 {
		t.Fatalf("records = %+v", c)
	}
	for range lastResponse(t, s).Calls() {
		t.Fatal("display-only call delta created a RequestedCallID")
	}
}

// sameProgress compares usage and status by value and deltas deeply.
func sameProgress(a, b modelexec.Progress) bool {
	if (a.UsageSnapshot == nil) != (b.UsageSnapshot == nil) || (a.UsageSnapshot != nil && !a.UsageSnapshot.Equal(*b.UsageSnapshot)) {
		return false
	}
	if (a.Status == nil) != (b.Status == nil) || (a.Status != nil && !a.Status.Equal(*b.Status)) {
		return false
	}
	a.UsageSnapshot, b.UsageSnapshot = nil, nil
	a.Status, b.Status = nil, nil
	return reflect.DeepEqual(a, b)
}

func TestProvisionalTruncationStopsContentAndCallForwarding(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	u0 := modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "a"}}
	uUsage := modelexec.Progress{UsageSnapshot: usageReport()}
	for _, u := range []modelexec.Progress{
		u0,
		// A kind conflict on the existing item truncates the cache and stops
		// forwarding content and call deltas.
		{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "b"}},
		{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "c"}},
		{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 2, Name: "read", Arguments: []byte(`{}`)}},
		uUsage,
	} {
		sc.emit(t, u)
	}
	evs := requireEvents(t, sub, stage(sessionruntime.RunStageRequestCommit), committed, stage(sessionruntime.RunStageAdmission),
		stage(sessionruntime.RunStageInvoke), progress, truncated, progress)
	if got := evs[4].ModelProgress.Progress; !sameProgress(got, u0) {
		t.Fatalf("first progress = %+v, want %+v", got, u0)
	}
	st, late := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	prov := st.Provisional
	if prov == nil || prov.Run != run || !prov.Truncated || provisionalText(prov) != "a" || prov.Usage == nil || !prov.Usage.Equal(*usageReport()) {
		t.Fatalf("Provisional = %+v", prov)
	}
	if tr := evs[5].ProvisionalTruncated; tr.Run != run || tr.RunID != prov.RunID || tr.RequestID != prov.RequestID {
		t.Fatalf("ProvisionalTruncated = %+v", tr)
	}
	if got := evs[6].ModelProgress.Progress; !sameProgress(got, uUsage) {
		t.Fatalf("usage progress = %+v, want %+v", got, uUsage)
	}
	requireNoEvent(t, sub)
	requireNoEvent(t, late)
	sc.finish(t, modelexec.Outcome{Response: textResponse("ac")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, sub, runResolved...)
	requireEvents(t, late, runResolved...)
}

func TestProvisionalPayloadLimitsTruncateBelowCommitLimits(t *testing.T) {
	const partBytes, payloadMax = 100, 1024
	sc := newScripted()
	p := newPrepared(t, sc, func(c *sessionruntime.Config) {
		// Only the provisional cache's cumulative budget is tighter; each
		// delta, the request, and the final response still fit.
		c.Session.Policy.PayloadLimits.MaxBytes = payloadMax
	})
	if l := p.config().Session.Policy; l.PayloadLimits.MaxBytes >= l.CommitLimits.MaxBytes || partBytes > l.PayloadLimits.MaxStringBytes {
		t.Fatalf("limits = %+v", l)
	}
	part := func(i int) modelexec.Progress {
		return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{PartIndex: i, Kind: session.ResponseContentOutput, Text: strings.Repeat(string(rune('a'+i)), partBytes)}}
	}
	_, live := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	// Eleven valid parts sum past PayloadLimits.MaxBytes; the eleventh
	// truncates the cache, emits EventProvisionalTruncated, and suppresses
	// further content/call deltas so live and late subscribers match.
	n := payloadMax/partBytes + 1
	var kept strings.Builder
	for i := range n {
		sc.emit(t, part(i))
		if i < n-1 {
			kept.WriteString(part(i).ContentDelta.Text)
		}
	}
	wantLive := append(slices.Clone(runStart), make([]want, n-1)...)
	for i := range n - 1 {
		wantLive[len(runStart)+i] = progress
	}
	wantLive = append(wantLive, truncated)
	liveEvs := requireEvents(t, live, wantLive...)
	var liveText strings.Builder
	for i := range n - 1 {
		liveText.WriteString(liveEvs[len(runStart)+i].ModelProgress.Progress.ContentDelta.Text)
	}
	if liveText.String() != kept.String() {
		t.Fatalf("live prefix = %q, want %q", liveText.String(), kept.String())
	}
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.Provisional == nil || st.Provisional.Run != run || !st.Provisional.Truncated || provisionalText(st.Provisional) != kept.String() {
		t.Fatalf("Provisional = %+v", st.Provisional)
	}
	// Further content deltas are suppressed (no gap after truncation), while
	// UsageSnapshot continues forwarding to both subscribers.
	sc.emit(t, part(n))
	requireNoEvent(t, live)
	requireNoEvent(t, sub)
	u := modelexec.Progress{UsageSnapshot: usageReport()}
	sc.emit(t, u)
	for _, s := range []*sessionruntime.Subscription{live, sub} {
		if got := requireEvents(t, s, progress)[0].ModelProgress.Progress; !sameProgress(got, u) {
			t.Fatalf("usage progress = %+v, want %+v", got, u)
		}
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, live, runResolved...)
	requireEvents(t, sub, runResolved...)
	requireResponse(t, p.loaded(t, p.sid), res.RequestID, *textResponse("done"))
}
