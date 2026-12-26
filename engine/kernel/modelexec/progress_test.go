package modelexec_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// observed records Observer callbacks in one ordered log.
type observed struct {
	mu       sync.Mutex
	stages   []modelexec.Stage
	progress []modelexec.Progress
	// order interleaves "stage:<name>" and "progress" entries.
	order []string
}

func (o *observed) observer() modelexec.Observer {
	return modelexec.Observer{
		OnStage: func(s modelexec.Stage) {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.stages = append(o.stages, s)
			o.order = append(o.order, "stage:"+s.String())
		},
		OnProgress: func(p modelexec.Progress) {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.progress = append(o.progress, p)
			o.order = append(o.order, "progress")
		},
	}
}

// takeStages returns and clears the recorded stages.
func (o *observed) takeStages() []modelexec.Stage {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.stages
	o.stages = nil
	return s
}

func observedInput(o *observed) modelexec.StepInput {
	in := stepInput()
	in.Observer = o.observer()
	return in
}

// requireProgress checks got deep-equals want.
func requireProgress(t *testing.T, got, want modelexec.Progress) {
	t.Helper()
	switch {
	case want.ContentDelta != nil:
		if got.ContentDelta == nil || got.CallDelta != nil || got.UsageSnapshot != nil || got.Status != nil || *got.ContentDelta != *want.ContentDelta {
			t.Fatalf("progress = %+v; want content %+v", got, *want.ContentDelta)
		}
	case want.CallDelta != nil:
		g, w := got.CallDelta, want.CallDelta
		if g == nil || got.ContentDelta != nil || got.UsageSnapshot != nil || got.Status != nil || g.ItemIndex != w.ItemIndex || g.ProviderCallID != w.ProviderCallID || g.Name != w.Name || !bytes.Equal(g.Arguments, w.Arguments) {
			t.Fatalf("progress = %+v; want call %+v", got, *w)
		}
	case want.UsageSnapshot != nil:
		if got.UsageSnapshot == nil || got.ContentDelta != nil || got.CallDelta != nil || got.Status != nil || !got.UsageSnapshot.Equal(*want.UsageSnapshot) {
			t.Fatalf("progress = %+v; want usage %+v", got, *want.UsageSnapshot)
		}
	default:
		if got.Status == nil || got.ContentDelta != nil || got.CallDelta != nil || got.UsageSnapshot != nil || !got.Status.Equal(*want.Status) {
			t.Fatalf("progress = %+v; want status %+v", got, *want.Status)
		}
	}
}

func TestProgressStreamsDetachedDisplayOnlyUpdates(t *testing.T) {
	f := newFixture(t)
	var o observed
	usage1, usage2 := usageReport(), usageReport()
	*usage2.Buckets[0].Counters.Output = 9
	// The final usage differs from every provisional snapshot.
	finalUsage := usageReport()
	*finalUsage.Buckets[0].Counters.Output = 42
	args := []byte(`{"pa`)
	want := []modelexec.Progress{
		{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 0, Kind: session.ResponseContentReasoning, Text: "thinking"}},
		{ContentDelta: &modelexec.ContentDelta{ItemIndex: 1, PartIndex: 0, Kind: session.ResponseContentOutput, Text: "hel"}},
		{ContentDelta: &modelexec.ContentDelta{ItemIndex: 1, PartIndex: 0, Kind: session.ResponseContentOutput, Text: "lo"}},
		{ContentDelta: &modelexec.ContentDelta{ItemIndex: 2, PartIndex: 1, Kind: session.ResponseContentRefusal, Text: ""}},
		{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "call-a", Name: "read", Arguments: bytes.Clone(args)}},
		{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 3, Arguments: []byte(`th"}`)}},
		{UsageSnapshot: new(usage1.Clone())},
		{UsageSnapshot: new(usage2.Clone())},
	}
	inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
		for _, p := range want[:4] {
			emit(p)
		}
		// Reuse the Invoker's buffers after each emit.
		call := modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "call-a", Name: "read", Arguments: args}
		emit(modelexec.Progress{CallDelta: &call})
		copy(args, "XXXX")
		call.Name = "mutated"
		emit(want[5])
		emit(modelexec.Progress{UsageSnapshot: usage1})
		*usage1.Buckets[0].Counters.Input = -1
		*usage1.Buckets[0].SelectedRoute = "mutated"
		usage1.Buckets[0] = session.UsageBucket{}
		emit(modelexec.Progress{UsageSnapshot: usage2})
		usage2.Buckets[0].SelectedModel = new("mutated")
		return modelexec.Outcome{Response: textResponse("hello"), Usage: new(finalUsage.Clone())}, nil
	})
	res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background())
	if err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if len(o.progress) != len(want) {
		t.Fatalf("OnProgress calls = %d; want %d", len(o.progress), len(want))
	}
	for i := range want {
		requireProgress(t, o.progress[i], want[i])
	}
	wantOrder := []string{"stage:request-commit", "stage:admission", "stage:invoke"}
	for range want {
		wantOrder = append(wantOrder, "progress")
	}
	wantOrder = append(wantOrder, "stage:outcome-commit", "stage:completed")
	if !slices.Equal(o.order, wantOrder) {
		t.Fatalf("observer order = %v; want %v", o.order, wantOrder)
	}
	// CallDelta is display-only: the committed text response has no calls.
	if len(res.RequestedCalls) != 0 {
		t.Fatalf("RequestedCalls = %v; want none", res.RequestedCalls)
	}
	snap := f.snapshot(t)
	if c := countRecords(snap); c.responses != 1 || c.dispositions != 0 || c.usages != 1 {
		t.Fatalf("records = %+v", c)
	}
	for range lastResponse(t, snap).Calls() {
		t.Fatal("CallDelta created a requested call")
	}
	requireResponse(t, snap, res.RequestID, *textResponse("hello"))
	// Committed usage is Outcome.Usage, never the last UsageSnapshot.
	if u := lastUsage(t, snap); u.ID() != res.UsageID || !u.Report().MutableClone().Equal(*finalUsage) {
		t.Fatalf("committed usage = %+v (id %v), want %+v (id %v)", u.Report().MutableClone(), u.ID(), *finalUsage, res.UsageID)
	}
}

func TestUsageSnapshotDefaultsSelectedRoute(t *testing.T) {
	cases := map[string]struct {
		opts  []fixtureOption
		usage func() *session.UsageReport
		route string
	}{
		// Only the unlabeled bucket defaults; "fallback" is kept verbatim.
		"mixed labels": {usage: mixedRouteUsage, route: "test"},
		"all labeled":  {usage: usageReport, route: "test"},
		"unlabeled":    {usage: routelessUsage, route: "test"},
		// Defaulting pushes the snapshot over Limits, so it is dropped like
		// any other over-limit update.
		"over limits after defaulting": {opts: []fixtureOption{withBindingRoute(longRoute)}, usage: routelessUsage},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			var o observed
			usage := tc.usage()
			before := usage.Clone()
			inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
				emit(modelexec.Progress{UsageSnapshot: usage})
				if !usage.Equal(before) {
					t.Error("emit mutated the Invoker's snapshot")
				}
				return modelexec.Outcome{Response: textResponse("ok")}, nil
			})
			if res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background()); err != nil || res.Stage != modelexec.StageCompleted {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if tc.route == "" {
				if len(o.progress) != 0 {
					t.Fatalf("OnProgress calls = %d; want the snapshot dropped", len(o.progress))
				}
				return
			}
			if len(o.progress) != 1 {
				t.Fatalf("OnProgress calls = %d; want 1", len(o.progress))
			}
			requireProgress(t, o.progress[0], modelexec.Progress{UsageSnapshot: new(withSelectedRoute(&before, tc.route))})
		})
	}
}

func TestProgressClone(t *testing.T) {
	if got := (modelexec.Progress{}).Clone(); got != (modelexec.Progress{}) {
		t.Fatalf("zero Clone() = %+v", got)
	}
	orig := modelexec.Progress{
		ContentDelta:  &modelexec.ContentDelta{ItemIndex: 1, PartIndex: 2, Kind: session.ResponseContentOutput, Text: "x"},
		CallDelta:     &modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "id", Name: "n", Arguments: []byte("args")},
		UsageSnapshot: usageReport(),
		Status:        &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1, Summary: "retry"},
	}
	wantUsage := orig.UsageSnapshot.Clone()
	wantStatus := orig.Status.Clone()
	c := orig.Clone()
	if c.ContentDelta == orig.ContentDelta || c.CallDelta == orig.CallDelta || c.UsageSnapshot == orig.UsageSnapshot || c.Status == orig.Status {
		t.Fatal("Clone shares branch pointers")
	}
	orig.ContentDelta.Text = "mutated"
	orig.CallDelta.Arguments[0] = 'X'
	*orig.UsageSnapshot.Buckets[0].Counters.Input = -1
	*orig.UsageSnapshot.Buckets[0].SelectedModel = "mutated"
	orig.UsageSnapshot.Buckets[0].SelectedRoute = nil
	orig.Status.Summary = "mutated"
	if c.ContentDelta.Text != "x" || string(c.CallDelta.Arguments) != "args" || !c.UsageSnapshot.Equal(wantUsage) || !c.Status.Equal(wantStatus) {
		t.Fatalf("Clone aliases source: %+v %+v %+v %+v", *c.ContentDelta, *c.CallDelta, *c.UsageSnapshot, *c.Status)
	}
	nilArgs := modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{}}.Clone()
	if nilArgs.CallDelta.Arguments != nil {
		t.Fatal("Clone materialized nil Arguments")
	}
}

func TestProgressInvalidUpdatesDropped(t *testing.T) {
	limits := commitLimits()
	long := func(n int) string { return strings.Repeat("a", n) }
	content := func(d modelexec.ContentDelta) modelexec.Progress { return modelexec.Progress{ContentDelta: &d} }
	call := func(d modelexec.RequestedCallDelta) modelexec.Progress { return modelexec.Progress{CallDelta: &d} }
	output := session.ResponseContentOutput
	overBuckets := usageReport()
	overBuckets.Buckets = make([]session.UsageBucket, limits.MaxArrayElements+1)
	overLabel := usageReport()
	overLabel.Buckets[0].SelectedModel = new(long(limits.MaxStringBytes + 1))
	invalid := map[string]modelexec.Progress{
		"zero":                          {},
		"content and call":              {ContentDelta: &modelexec.ContentDelta{Kind: output}, CallDelta: &modelexec.RequestedCallDelta{}},
		"call and usage":                {CallDelta: &modelexec.RequestedCallDelta{}, UsageSnapshot: usageReport()},
		"negative item":                 content(modelexec.ContentDelta{ItemIndex: -1, Kind: output}),
		"negative part":                 content(modelexec.ContentDelta{PartIndex: -1, Kind: output}),
		"empty kind":                    content(modelexec.ContentDelta{}),
		"unknown kind":                  content(modelexec.ContentDelta{Kind: "summary"}),
		"invalid UTF-8 text":            content(modelexec.ContentDelta{Kind: output, Text: "\xff"}),
		"text over limit":               content(modelexec.ContentDelta{Kind: output, Text: long(limits.MaxStringBytes + 1)}),
		"negative call item":            call(modelexec.RequestedCallDelta{ItemIndex: -1}),
		"invalid UTF-8 call id":         call(modelexec.RequestedCallDelta{ProviderCallID: "\xc3"}),
		"invalid UTF-8 name":            call(modelexec.RequestedCallDelta{Name: "\xc3"}),
		"call id over limit":            call(modelexec.RequestedCallDelta{ProviderCallID: long(limits.MaxStringBytes + 1)}),
		"name over limit":               call(modelexec.RequestedCallDelta{Name: long(limits.MaxStringBytes + 1)}),
		"arguments over limit":          call(modelexec.RequestedCallDelta{Arguments: make([]byte, limits.MaxByteStringBytes+1)}),
		"withdrawn usage":               {UsageSnapshot: &session.UsageReport{State: session.UsageReportWithdrawn}},
		"stateless usage":               {UsageSnapshot: &session.UsageReport{}},
		"usage over array limit":        {UsageSnapshot: overBuckets},
		"usage label over string limit": {UsageSnapshot: overLabel},
	}
	sentinel := modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: output, Text: long(limits.MaxStringBytes)}}
	for name, p := range invalid {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var o observed
			inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
				emit(p)
				emit(sentinel)
				return modelexec.Outcome{Response: textResponse("ok")}, nil
			})
			res, err := newInteraction(t, f, inv, observedInput(&o)).Execute(context.Background())
			if err != nil || res.Stage != modelexec.StageCompleted {
				t.Fatalf("Execute() = %+v, %v", res, err)
			}
			if len(o.progress) != 1 {
				t.Fatalf("OnProgress calls = %d; want only the sentinel", len(o.progress))
			}
			requireProgress(t, o.progress[0], sentinel)
		})
	}
}

func TestEmitNonNilWithoutObserver(t *testing.T) {
	f := newFixture(t)
	var inv *invoker
	inv = &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		inv.emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "x"}})
		inv.emit(modelexec.Progress{})
		return modelexec.Outcome{Response: textResponse("ok")}, nil
	}}
	if res, err := newInteraction(t, f, inv, stepInput()).Execute(context.Background()); err != nil || res.Stage != modelexec.StageCompleted {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if inv.emit == nil {
		t.Fatal("Invoke received nil emit")
	}
	inv.emit(modelexec.Progress{UsageSnapshot: usageReport()}) // after return: dropped
}

// TestEmitBarrierWithConcurrentEmitters races Invoker-owned emitters against
// Invoke's return or panic: OnProgress calls never overlap, and none runs once
// the Interaction leaves StageInvoke.
func TestEmitBarrierWithConcurrentEmitters(t *testing.T) {
	for _, panics := range []bool{false, true} {
		name := "return"
		if panics {
			name = "panic"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var (
				stage    atomic.Int32
				inFlight atomic.Int32
				calls    atomic.Int32
				late     atomic.Int32
				overlap  atomic.Int32
				first    = make(chan struct{})
				once     sync.Once
				stop     = make(chan struct{})
				wg       sync.WaitGroup
			)
			input := stepInput()
			input.Observer = modelexec.Observer{
				OnStage: func(s modelexec.Stage) { stage.Store(int32(s)) },
				OnProgress: func(modelexec.Progress) {
					if inFlight.Add(1) != 1 {
						overlap.Add(1)
					}
					if modelexec.Stage(stage.Load()) != modelexec.StageInvoke {
						late.Add(1)
					}
					calls.Add(1)
					once.Do(func() { close(first) })
					inFlight.Add(-1)
				},
			}
			delta := modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "x"}}
			inv := streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
				for range 4 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							select {
							case <-stop:
								emit(delta) // strictly after Invoke returned
								return
							default:
								emit(delta)
							}
						}
					}()
				}
				<-first
				if panics {
					panic("invoker bug")
				}
				return modelexec.Outcome{Response: textResponse("ok")}, nil
			})
			it := newInteraction(t, f, inv, input)
			func() {
				defer func() {
					if r := recover(); (r != nil) != panics {
						t.Fatalf("recover() = %v", r)
					}
				}()
				if _, err := it.Execute(context.Background()); err != nil {
					t.Fatalf("Execute() = %v", err)
				}
			}()
			after := calls.Load()
			close(stop)
			wg.Wait()
			if overlap.Load() != 0 || late.Load() != 0 || calls.Load() != after || after == 0 {
				t.Fatalf("overlapping %d, late %d, calls %d then %d", overlap.Load(), late.Load(), after, calls.Load())
			}
		})
	}
}

func TestObserverStages(t *testing.T) {
	const (
		rc   = modelexec.StageRequestCommit
		adm  = modelexec.StageAdmission
		inv  = modelexec.StageInvoke
		oc   = modelexec.StageOutcomeCommit
		cf   = modelexec.StageCaptureFailed
		done = modelexec.StageCompleted
	)
	requireStages := func(t *testing.T, o *observed, want ...modelexec.Stage) {
		t.Helper()
		if got := o.takeStages(); !slices.Equal(got, want) {
			t.Fatalf("stages = %v; want %v", got, want)
		}
	}
	failAppends := func(f *fixture) {
		f.backend.setHook(func(context.Context, func() (history.Observation, error)) (history.Observation, error) {
			return history.Observation{}, errStorage
		})
	}
	t.Run("completed", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		if _, err := newInteraction(t, f, returning(modelexec.Outcome{Response: textResponse("ok")}), observedInput(&o)).Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
		requireStages(t, &o, rc, adm, inv, oc, done)
	})
	t.Run("request commit retry", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		it := newInteraction(t, f, returning(modelexec.Outcome{Response: textResponse("ok")}), observedInput(&o))
		failAppends(f)
		if _, err := it.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() = %v", err)
		}
		requireStages(t, &o, rc)
		f.backend.setHook(nil)
		if _, err := it.RetryCommit(context.Background()); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		requireStages(t, &o, rc, adm, inv, oc, done)
	})
	t.Run("outcome commit retry", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		it := newInteraction(t, f, &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			failAppends(f)
			return modelexec.Outcome{Response: textResponse("ok")}, nil
		}}, observedInput(&o))
		if _, err := it.Execute(context.Background()); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatalf("Execute() = %v", err)
		}
		requireStages(t, &o, rc, adm, inv, oc)
		f.backend.setHook(nil)
		if _, err := it.RetryCommit(context.Background()); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		requireStages(t, &o, oc, done)
	})
	t.Run("invoke error", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		errInvoke := errors.New("provider aborted")
		it := newInteraction(t, f, streamer(func(_ context.Context, _ modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
			emit(modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: "partial"}})
			return modelexec.Outcome{Response: textResponse("partial")}, errInvoke
		}), observedInput(&o))
		if res, err := it.Execute(context.Background()); !errors.Is(err, errInvoke) || res.Stage != inv {
			t.Fatalf("Execute() = %+v, %v", res, err)
		}
		requireStages(t, &o, rc, adm, inv)
		if len(o.progress) != 1 {
			t.Fatalf("OnProgress calls = %d", len(o.progress))
		}
		if c := countRecords(f.loaded(t)); c.responses != 0 || c.failures != 0 {
			t.Fatalf("records = %+v; error must persist no outcome", c)
		}
	})
	t.Run("capture failed", func(t *testing.T) {
		f := newFixture(t)
		var o observed
		if _, err := newInteraction(t, f, returning(modelexec.Outcome{}), observedInput(&o)).Execute(context.Background()); !errors.Is(err, modelexec.ErrCaptureFailed) {
			t.Fatalf("Execute() = %v", err)
		}
		requireStages(t, &o, rc, adm, inv, oc, cf)
	})
}
