package sessionruntime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/modelresilience"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

var errPolicy = errors.New("policy refused")

// testPolicy tags the Model of every binding it normalizes and drops
// unmatched private replay data. It refuses the Model "bad" and, once the
// matching flag is set, every binding or replay computation.
type testPolicy struct {
	tag                       string
	failNormalize, failReplay atomic.Bool
	replays                   atomic.Int32
}

func (p *testPolicy) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	if p.failNormalize.Load() || b.Model == "bad" {
		return session.ModelBinding{}, errPolicy
	}
	b.Model = p.tag + ":" + b.Model
	return b, nil
}

func (p *testPolicy) ReplayParameters(session.ModelBindingView, []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	p.replays.Add(1)
	if p.failReplay.Load() {
		return modelrequestformat.ParametersV1{}, errPolicy
	}
	return modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}, nil
}

// policyInvoker is an Invoker that is also its own ModelPolicy.
type policyInvoker struct {
	*invoker
	modelexec.ModelPolicy
}

// wrapInvoker is a policy-less decorator exposing its inner Invoker.
type wrapInvoker struct{ inner modelexec.Invoker }

func (w *wrapInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return w.inner.Invoke(ctx, req, emit)
}

func (w *wrapInvoker) Unwrap() modelexec.Invoker { return w.inner }

// wrapN decorates inner n times.
func wrapN(inner modelexec.Invoker, n int) modelexec.Invoker {
	for range n {
		inner = &wrapInvoker{inner: inner}
	}
	return inner
}

func resilient(t *testing.T, inner modelexec.Invoker) modelexec.Invoker {
	t.Helper()
	inv, err := modelresilience.Wrap(inner, modelresilience.Config{Clock: newHost().commitClock})
	if err != nil {
		t.Fatalf("modelresilience.Wrap() = %v", err)
	}
	return inv
}

func boundModel(t *testing.T, p *prepared) string {
	t.Helper()
	mb, ok := p.snapshot(t).ModelBinding()
	if !ok {
		t.Fatal("no ModelBinding")
	}
	return mb.Model()
}

func TestModelPolicyResolution(t *testing.T) {
	invPolicy, explicit := &testPolicy{tag: "invoker"}, &testPolicy{tag: "explicit"}
	cases := map[string]struct {
		inv        func(*testing.T, *invoker) modelexec.Invoker
		tweak      func(*sessionruntime.Config)
		wantModel  string
		wantPolicy *testPolicy // nil: no policy, so private replay fails closed
	}{
		"invoker implements policy": {
			inv:        func(_ *testing.T, s *invoker) modelexec.Invoker { return policyInvoker{s, invPolicy} },
			wantModel:  "invoker:test-model",
			wantPolicy: invPolicy,
		},
		"resilience wrapper unwraps to policy": {
			inv:        func(t *testing.T, s *invoker) modelexec.Invoker { return resilient(t, policyInvoker{s, invPolicy}) },
			wantModel:  "invoker:test-model",
			wantPolicy: invPolicy,
		},
		"resilience wrapper over policy-less invoker": {
			inv:       func(t *testing.T, s *invoker) modelexec.Invoker { return resilient(t, s) },
			wantModel: "test-model",
		},
		"explicit policy overrides invoker policy": {
			inv:        func(_ *testing.T, s *invoker) modelexec.Invoker { return policyInvoker{s, invPolicy} },
			tweak:      func(c *sessionruntime.Config) { c.ModelPolicy = explicit },
			wantModel:  "explicit:test-model",
			wantPolicy: explicit,
		},
		"explicit policy with policy-less invoker": {
			inv:        func(t *testing.T, s *invoker) modelexec.Invoker { return resilient(t, s) },
			tweak:      func(c *sessionruntime.Config) { c.ModelPolicy = explicit },
			wantModel:  "explicit:test-model",
			wantPolicy: explicit,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			invPolicy.replays.Store(0)
			explicit.replays.Store(0)
			script, _ := turns(richResponse(), textResponse("done"))
			p := newPrepared(t, tc.inv(t, script), tc.tweak)
			if got := boundModel(t, p); got != tc.wantModel {
				t.Fatalf("bound Model = %q; want %q", got, tc.wantModel)
			}
			res, err := runWait(p.rt, userRun("hello"))
			if tc.wantPolicy == nil {
				if !errors.Is(err, modelrequest.ErrIncompatiblePrivateReplay) || res.EndReason != session.RunEndedError || res.Turns != 1 {
					t.Fatalf("run = %+v, %v; want ErrIncompatiblePrivateReplay ending RunEndedError", res, err)
				}
				return
			}
			if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 2 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			for _, pol := range []*testPolicy{invPolicy, explicit} {
				if got := pol.replays.Load(); (pol == tc.wantPolicy) != (got > 0) {
					t.Fatalf("policy %q ReplayParameters calls = %d; want used=%t", pol.tag, got, pol == tc.wantPolicy)
				}
			}
		})
	}
}

func TestModelPolicyDiscoveryIsBounded(t *testing.T) {
	pol := &testPolicy{tag: "deep"}
	for name, tc := range map[string]struct {
		inv  func() modelexec.Invoker
		want string
	}{
		"16 hops reaches the policy":    {inv: func() modelexec.Invoker { return wrapN(policyInvoker{returning(modelexec.Outcome{}), pol}, 16) }, want: "deep:test-model"},
		"17 hops resolves to no policy": {inv: func() modelexec.Invoker { return wrapN(policyInvoker{returning(modelexec.Outcome{}), pol}, 17) }, want: "test-model"},
		"cyclic unwrap resolves to no policy": {inv: func() modelexec.Invoker {
			w := &wrapInvoker{}
			w.inner = w
			return w
		}, want: "test-model"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPrepared(t, tc.inv(), nil)
			if got := boundModel(t, p); got != tc.want {
				t.Fatalf("bound Model = %q; want %q", got, tc.want)
			}
		})
	}
}

func newPolicyRuntime(t *testing.T, pol *testPolicy, inv modelexec.Invoker, tweak func(*sessionruntime.Config)) *prepared {
	t.Helper()
	return newPrepared(t, inv, func(c *sessionruntime.Config) {
		c.ModelPolicy = pol
		if tweak != nil {
			tweak(c)
		}
	})
}

func TestAuthoringReplaceModelBindingNormalizes(t *testing.T) {
	p := newPolicyRuntime(t, &testPolicy{tag: "n"}, nil, nil)
	in := binding()
	in.Model = "other"
	if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(in) }); err != nil {
		t.Fatalf("Commit() = %v", err)
	}
	if in.Model != "other" {
		t.Fatalf("input Model mutated to %q", in.Model)
	}
	for _, s := range []session.Snapshot{p.snapshot(t), p.loaded(t, p.sid)} {
		if mb, ok := s.ModelBinding(); !ok || mb.Model() != "n:other" {
			t.Fatalf("persisted binding ok=%t, want Model n:other", ok)
		}
	}
}

func TestAuthoringReplaceModelBindingRejectedBeforeStorage(t *testing.T) {
	bad := binding()
	bad.Model = "bad"

	t.Run("Commit returning the error commits nothing", func(t *testing.T) {
		p := newPolicyRuntime(t, &testPolicy{tag: "n"}, nil, nil)
		appends, head := p.store.appends.Load(), p.snapshot(t).Head()
		if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
			if err := a.ReplaceRootInstructions(rootInstructions("discarded")); err != nil {
				return err
			}
			return a.ReplaceModelBinding(bad)
		}); !errors.Is(err, errPolicy) {
			t.Fatalf("Commit() = %v; want %v", err, errPolicy)
		}
		if p.store.appends.Load() != appends || p.snapshot(t).Head() != head {
			t.Fatal("refused binding reached storage")
		}
		mustIdle(t, p.rt)
	})

	t.Run("a refused addition leaves earlier and later additions intact", func(t *testing.T) {
		p := newPolicyRuntime(t, &testPolicy{tag: "n"}, nil, nil)
		var refused error
		if _, err := p.rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
			if err := a.ReplaceRootInstructions(rootInstructions("kept-root")); err != nil {
				return err
			}
			refused = a.ReplaceModelBinding(bad)
			return a.ReplaceUserInstructions(testUserInstructions("kept-user"))
		}); err != nil || !errors.Is(refused, errPolicy) {
			t.Fatalf("Commit() = %v, refused = %v", err, refused)
		}
		s := p.loaded(t, p.sid)
		if mb, _ := s.ModelBinding(); mb.Model() != "n:test-model" {
			t.Fatalf("binding Model = %q; refused replacement was committed", mb.Model())
		}
		root, _ := s.RootInstructions()
		user, ok := s.UserInstructions()
		if root.Blocks().Len() != 1 || !ok || user.Blocks().Len() != 1 {
			t.Fatal("earlier or later additions were lost")
		}
	})

	for _, turn := range []int{1, 2} {
		t.Run("PrepareTurn turn "+string(rune('0'+turn)), func(t *testing.T) {
			inv, _ := turns(oneCall(), textResponse("unused"))
			p := newPolicyRuntime(t, &testPolicy{tag: "n"}, inv, func(c *sessionruntime.Config) {
				c.PrepareTurn = func(_ context.Context, in sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
					if in.Turn != turn {
						return nil, nil
					}
					return func(a *sessionruntime.Authoring) error {
						if err := a.ReplaceRootInstructions(rootInstructions("discarded")); err != nil {
							return err
						}
						return a.ReplaceModelBinding(bad)
					}, nil
				}
			})
			before := p.store.appends.Load()
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, errPolicy) {
				t.Fatalf("run = %+v, %v; want %v", res, err, errPolicy)
			}
			s := p.loaded(t, p.sid)
			if mb, _ := s.ModelBinding(); mb.Model() != "n:test-model" {
				t.Fatalf("binding Model = %q", mb.Model())
			}
			if root, _ := s.RootInstructions(); root.MutableClone().Blocks[0].Parts[0].Text == nil || *root.MutableClone().Blocks[0].Parts[0].Text != "be helpful" {
				t.Fatal("refused PrepareTurn batch changed root instructions")
			}
			if turn == 1 {
				if res.Stage != sessionruntime.RunStageRequestCommit || p.store.appends.Load() != before || inv.calls.Load() != 0 {
					t.Fatalf("turn 1 refusal = %+v, appends %d -> %d, invokes %d", res, before, p.store.appends.Load(), inv.calls.Load())
				}
				return
			}
			if res.EndReason != session.RunEndedError || res.Turns != 1 || inv.calls.Load() != 1 {
				t.Fatalf("turn 2 refusal = %+v", res)
			}
			requireEnded(t, s, res.RunID, session.RunEndedError)
		})
	}
}

// A policy error while constructing a request (a binding committed before the
// policy would refuse it, or a replay selection that fails closed) aborts
// Turn 1 before any commit and closes an accepted run on a later turn.
func TestRunPolicyErrorsDuringRequestConstruction(t *testing.T) {
	for name, fail := range map[string]func(*testPolicy){
		"normalize binding": func(p *testPolicy) { p.failNormalize.Store(true) },
		"replay parameters": func(p *testPolicy) { p.failReplay.Store(true) },
	} {
		t.Run(name+" on turn 1", func(t *testing.T) {
			pol := &testPolicy{tag: "n"}
			inv, _ := turns(textResponse("unused"))
			p := newPolicyRuntime(t, pol, inv, nil)
			fail(pol)
			before, head := p.store.appends.Load(), p.snapshot(t).Head()
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, errPolicy) || res.Stage != sessionruntime.RunStageRequestCommit || res.RunID != (session.RunID{}) ||
				res.RequestCommit.Proposal != (history.CommitRef{}) || res.Invoked || inv.calls.Load() != 0 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			if p.store.appends.Load() != before || p.snapshot(t).Head() != head {
				t.Fatal("refused request reached storage")
			}
			if c := countRecords(p.snapshot(t)); c.requests != 0 || c.failures != 0 || c.runs != 0 {
				t.Fatalf("records = %+v", c)
			}
			mustIdle(t, p.rt)
		})
		t.Run(name+" on a later turn", func(t *testing.T) {
			pol := &testPolicy{tag: "n"}
			inv := &invoker{}
			inv.fn = func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
				fail(pol) // after Turn 1's request was built
				return modelexec.Outcome{Response: oneCall()}, nil
			}
			p := newPolicyRuntime(t, pol, inv, func(c *sessionruntime.Config) { c.ToolExecutor = &toolExec{} })
			res, err := runWait(p.rt, userRun("hello"))
			if !errors.Is(err, errPolicy) || res.EndReason != session.RunEndedError || res.Stage != sessionruntime.RunStageCompleted ||
				res.Turns != 1 || inv.calls.Load() != 1 {
				t.Fatalf("run = %+v, %v", res, err)
			}
			s := p.loaded(t, p.sid)
			requireEnded(t, s, res.RunID, session.RunEndedError)
			if c := countRecords(s); c.requests != 1 || c.failures != 0 || c.responses != 1 {
				t.Fatalf("records = %+v; want exactly Turn 1's request and response", c)
			}
			mustIdle(t, p.rt)
		})
	}
}
