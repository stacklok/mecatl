package sessionruntime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func waitForRunEnded(t *testing.T, sub *sessionruntime.Subscription) *sessionruntime.RunEndedEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		ev, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("sub.Next() = %v", err)
		}
		if ev.Kind == sessionruntime.EventRunEnded {
			return ev.RunEnded
		}
	}
}

func TestRunFailureClassAndMetadataPropagationAndIsolation(t *testing.T) {
	meta := modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		RetryAfter:        7 * time.Second,
		HTTPStatus:        429,
		TransportKind:     modelexec.TransportFailureNone,
	}
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		m := meta
		return modelexec.Outcome{
			Failure:         &session.InvocationFailure{Class: session.InvocationFailureRateLimit},
			FailureMetadata: &m,
		}, nil
	}}
	p := newPrepared(t, inv, nil)
	_, sub1 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	_, sub2 := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})

	run := startRun(t, p.rt, userRun("hello"))
	res, err := run.Wait(context.Background())
	if err != nil || res.Stage != sessionruntime.RunStageCompleted || res.EndReason != session.RunEndedError {
		t.Fatalf("Wait() = %+v, %v", res, err)
	}
	if res.OutcomeKind != modelexec.OutcomeFailure || res.ResponseTerminal != "" {
		t.Fatalf("OutcomeKind=%v ResponseTerminal=%q", res.OutcomeKind, res.ResponseTerminal)
	}
	if res.FailureClass != session.InvocationFailureRateLimit {
		t.Fatalf("FailureClass = %q, want rate-limit", res.FailureClass)
	}
	if res.FailureMetadata == nil || *res.FailureMetadata != meta {
		t.Fatalf("FailureMetadata = %+v, want %+v", res.FailureMetadata, meta)
	}

	ev1 := waitForRunEnded(t, sub1)
	ev2 := waitForRunEnded(t, sub2)
	if ev1.Result.FailureClass != session.InvocationFailureRateLimit || ev1.Result.FailureMetadata == nil || *ev1.Result.FailureMetadata != meta {
		t.Fatalf("sub1 RunEnded = %+v", ev1.Result)
	}
	// Mutate sub1 and Wait() results; sub2 and Run.Status() must stay unaffected.
	ev1.Result.FailureMetadata.HTTPStatus = 500
	ev1.Result.FailureMetadata.RetryAfter = 99 * time.Second
	res.FailureMetadata.ProviderUnhealthy = false

	if ev2.Result.FailureMetadata == nil || *ev2.Result.FailureMetadata != meta {
		t.Fatalf("sub2 aliased sub1 mutation: %+v", ev2.Result.FailureMetadata)
	}
	st := run.Status()
	if st.Result.FailureClass != session.InvocationFailureRateLimit || st.Result.FailureMetadata == nil || *st.Result.FailureMetadata != meta {
		t.Fatalf("Status() aliased caller mutation: %+v", st.Result.FailureMetadata)
	}
	requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedError)
}

func TestRunFailureContextOverflowKeepsRunEndedError(t *testing.T) {
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		return modelexec.Outcome{
			Failure: &session.InvocationFailure{Class: session.InvocationFailureContextOverflow},
			FailureMetadata: &modelexec.FailureMetadata{
				RetryDisposition:  modelexec.RetryDispositionPermanent,
				ProviderUnhealthy: false,
				HTTPStatus:        400,
			},
		}, nil
	}}
	p := newPrepared(t, inv, nil)
	res, err := runWait(p.rt, userRun("too long"))
	if err != nil || res.Stage != sessionruntime.RunStageCompleted || res.EndReason != session.RunEndedError {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if res.FailureClass != session.InvocationFailureContextOverflow {
		t.Fatalf("FailureClass = %q, want context-overflow", res.FailureClass)
	}
	if res.FailureMetadata == nil || res.FailureMetadata.RetryDisposition != modelexec.RetryDispositionPermanent || res.FailureMetadata.ProviderUnhealthy {
		t.Fatalf("FailureMetadata = %+v", res.FailureMetadata)
	}
	requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedError)
}

func TestRunFailureStateAcrossTurnsAndSubsequentRuns(t *testing.T) {
	var step atomic.Int32
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		switch step.Add(1) {
		case 1:
			return modelexec.Outcome{Response: oneCall()}, nil
		case 2:
			return modelexec.Outcome{
				Failure: &session.InvocationFailure{Class: session.InvocationFailureUpstream},
				FailureMetadata: &modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionRetryable,
					ProviderUnhealthy: true,
					HTTPStatus:        503,
				},
			}, nil
		default:
			return modelexec.Outcome{Response: textResponse("recovered")}, nil
		}
	}}
	exec := &toolExec{}
	p := newToolRuntime(t, inv, exec)

	res1, err := runWait(p.rt, userRun("first"))
	if err != nil || res1.EndReason != session.RunEndedError || res1.ModelSteps != 2 || res1.ToolCalls != 1 {
		t.Fatalf("first run = %+v, %v", res1, err)
	}
	if res1.ResponseTerminal != "" || res1.FailureClass != session.InvocationFailureUpstream || res1.FailureMetadata == nil || res1.FailureMetadata.HTTPStatus != 503 {
		t.Fatalf("first run failure fields = %+v", res1)
	}

	res2, err := runWait(p.rt, userRun("second"))
	if err != nil || res2.EndReason != session.RunEndedCompleted {
		t.Fatalf("second run = %+v, %v", res2, err)
	}
	if res2.ResponseTerminal != session.ResponseTerminalNormal || res2.FailureClass != "" || res2.FailureMetadata != nil {
		t.Fatalf("second run carried stale failure fields = %+v", res2)
	}
}

func TestRunFailureMetadataPublishedOnlyAfterAcceptanceAndSurvivesCloseoutPause(t *testing.T) {
	t.Run("outcome commit pause", func(t *testing.T) {
		meta := modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			HTTPStatus:        502,
			TransportKind:     modelexec.TransportFailureConnectionReset,
		}
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			m := meta
			return modelexec.Outcome{
				Failure:         &session.InvocationFailure{Class: session.InvocationFailureTransport},
				FailureMetadata: &m,
			}, nil
		}}
		p := newPrepared(t, inv, nil)
		p.store.setHook(nth(2, failAppend)) // outcome commit uncertain
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageOutcomeCommit {
			t.Fatalf("paused = %+v, %v", paused, err)
		}
		if paused.FailureClass != "" || paused.FailureMetadata != nil {
			t.Fatalf("paused leaked failure fields: class=%q meta=%+v", paused.FailureClass, paused.FailureMetadata)
		}
		p.store.setHook(nil)
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedError {
			t.Fatalf("resumed = %+v, %v", res, err)
		}
		if res.FailureClass != session.InvocationFailureTransport || res.FailureMetadata == nil || *res.FailureMetadata != meta {
			t.Fatalf("resumed failure fields = %+v", res)
		}
	})

	t.Run("closeout pause preserves accepted failure fields", func(t *testing.T) {
		meta := modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			RetryAfter:        4 * time.Second,
			HTTPStatus:        429,
		}
		inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
			m := meta
			return modelexec.Outcome{
				Failure:         &session.InvocationFailure{Class: session.InvocationFailureRateLimit},
				FailureMetadata: &m,
			}, nil
		}}
		p := newPrepared(t, inv, nil)
		p.store.setHook(nth(3, failAppend)) // closeout commit uncertain
		run := startRun(t, p.rt, userRun("hello"))
		paused, err := run.Wait(context.Background())
		if !errors.Is(err, session.ErrAcceptanceUnknown) || paused.Stage != sessionruntime.RunStageCloseout || paused.EndReason != "" {
			t.Fatalf("paused = %+v, %v", paused, err)
		}
		if paused.FailureClass != session.InvocationFailureRateLimit || paused.FailureMetadata == nil || *paused.FailureMetadata != meta {
			t.Fatalf("paused lost accepted failure fields = %+v", paused)
		}
		p.store.setHook(nil)
		if err := run.RetryCommit(); err != nil {
			t.Fatalf("RetryCommit() = %v", err)
		}
		res, err := run.Wait(context.Background())
		if err != nil || res.EndReason != session.RunEndedError {
			t.Fatalf("resumed = %+v, %v", res, err)
		}
		if res.FailureClass != session.InvocationFailureRateLimit || res.FailureMetadata == nil || *res.FailureMetadata != meta {
			t.Fatalf("resumed failure fields = %+v", res)
		}
	})
}

func TestRunFailureInvalidMetadataEndsCaptureFailed(t *testing.T) {
	inv := &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) {
		return modelexec.Outcome{
			Failure:         &session.InvocationFailure{Class: session.InvocationFailureRateLimit},
			FailureMetadata: &modelexec.FailureMetadata{HTTPStatus: 99},
		}, nil
	}}
	p := newPrepared(t, inv, nil)
	res, err := runWait(p.rt, userRun("hello"))
	if !errors.Is(err, modelexec.ErrCaptureFailed) || res.EndReason != session.RunEndedCaptureFailed {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if res.FailureClass != "" || res.FailureMetadata != nil {
		t.Fatalf("invalid metadata leaked failure fields: %+v", res)
	}
	requireEnded(t, p.loaded(t, p.sid), res.RunID, session.RunEndedCaptureFailed)
}
