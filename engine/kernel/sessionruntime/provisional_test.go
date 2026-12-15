package sessionruntime_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func TestProvisionalResponseClone(t *testing.T) {
	if got := (sessionruntime.ProvisionalResponse{}).Clone(); !reflect.DeepEqual(got, sessionruntime.ProvisionalResponse{}) {
		t.Fatalf("zero Clone() = %+v", got)
	}
	orig := sessionruntime.ProvisionalResponse{
		LaunchID: 7,
		Items: []sessionruntime.ProvisionalItem{
			{ItemIndex: 0, Content: &sessionruntime.ProvisionalContent{Kind: session.ResponseContentOutput, Parts: []sessionruntime.ProvisionalTextPart{{PartIndex: 0, Text: "hello"}}}},
			{ItemIndex: 2, Call: &sessionruntime.ProvisionalCall{ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a":1}`)}},
		},
		Usage:     usageReport(),
		Truncated: true,
	}
	want := sessionruntime.ProvisionalResponse{
		LaunchID: 7,
		Items: []sessionruntime.ProvisionalItem{
			{ItemIndex: 0, Content: &sessionruntime.ProvisionalContent{Kind: session.ResponseContentOutput, Parts: []sessionruntime.ProvisionalTextPart{{PartIndex: 0, Text: "hello"}}}},
			{ItemIndex: 2, Call: &sessionruntime.ProvisionalCall{ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a":1}`)}},
		},
		Usage:     usageReport(),
		Truncated: true,
	}
	c := orig.Clone()
	if !sameProvisional(c, want) {
		t.Fatalf("Clone() = %+v, want %+v", c, want)
	}
	mutateProvisional(&c)
	if !sameProvisional(orig, want) {
		t.Fatalf("mutating the clone changed the original: %+v", orig)
	}
}

// sameProvisional compares usage by value and everything else deeply.
func sameProvisional(a, b sessionruntime.ProvisionalResponse) bool {
	if (a.Usage == nil) != (b.Usage == nil) || (a.Usage != nil && !a.Usage.Equal(*b.Usage)) {
		return false
	}
	a.Usage, b.Usage = nil, nil
	return reflect.DeepEqual(a, b)
}

// mutateProvisional rewrites every mutable field of p in place, including
// shared backing a shallow copy would alias.
func mutateProvisional(p *sessionruntime.ProvisionalResponse) {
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
		u.Raw.Data[0] = 'X'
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

// sameProgress compares usage by value and deltas deeply.
func sameProgress(a, b modelexec.Progress) bool {
	if (a.UsageSnapshot == nil) != (b.UsageSnapshot == nil) || (a.UsageSnapshot != nil && !a.UsageSnapshot.Equal(*b.UsageSnapshot)) {
		return false
	}
	a.UsageSnapshot, b.UsageSnapshot = nil, nil
	return reflect.DeepEqual(a, b)
}

func TestProvisionalTruncationKeepsRunAndProgress(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	run := startRun(t, p.rt, userRun("hello"))
	updates := []modelexec.Progress{
		{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "a"}},
		// A kind conflict on the existing item truncates the cache.
		{ContentDelta: &modelexec.ContentDelta{PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "b"}},
		{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "c"}},
		{UsageSnapshot: usageReport()},
	}
	for _, u := range updates {
		sc.emit(t, u)
	}
	// Live delivery continues past truncation.
	evs := requireEvents(t, sub, stage(sessionruntime.RunStageRequestCommit), committed, stage(sessionruntime.RunStageAdmission),
		stage(sessionruntime.RunStageInvoke), progress, progress, progress, progress)
	for i, u := range updates {
		if got := evs[4+i].ModelProgress.Progress; !sameProgress(got, u) {
			t.Fatalf("progress %d = %+v, want %+v", i, got, u)
		}
	}
	st, _ := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	prov := st.Provisional
	if prov == nil || !prov.Truncated || provisionalText(prov) != "a" || prov.Usage == nil || !prov.Usage.Equal(*usageReport()) {
		t.Fatalf("Provisional = %+v", prov)
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse("ac")}, nil)
	if res, err := run.Wait(context.Background()); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, sub, stage(sessionruntime.RunStageOutcomeCommit), committed, stage(sessionruntime.RunStageCloseout), committed, ended)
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
	run := startRun(t, p.rt, userRun("hello"))
	// Eleven valid parts sum past PayloadLimits.MaxBytes; the eleventh is
	// refused by the cache, not the stream.
	n := payloadMax/partBytes + 1
	var kept strings.Builder
	for i := range n {
		sc.emit(t, part(i))
		if i < n-1 {
			kept.WriteString(part(i).ContentDelta.Text)
		}
	}
	st, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	if st.Provisional == nil || !st.Provisional.Truncated || provisionalText(st.Provisional) != kept.String() {
		t.Fatalf("Provisional = %+v", st.Provisional)
	}
	// Live delivery continues past truncation.
	sc.emit(t, part(n))
	if got := requireEvents(t, sub, progress)[0].ModelProgress.Progress; !sameProgress(got, part(n)) {
		t.Fatalf("progress = %+v, want %+v", got, part(n))
	}
	sc.finish(t, modelexec.Outcome{Response: textResponse("done")}, nil)
	res, err := run.Wait(context.Background())
	if err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v, %v", res, err)
	}
	requireEvents(t, sub, runResolved...)
	requireResponse(t, p.loaded(t, p.sid), res.RequestID, *textResponse("done"))
}
