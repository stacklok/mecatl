package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// Distinct payload sentinels: no Event.Summary may contain any of them.
const (
	evUserText   = "SECRET_USER_TEXT_SENTINEL"
	evRootInstr  = "SECRET_ROOT_INSTR_SENTINEL"
	evDelta      = "SECRET_DELTA_TEXT_SENTINEL"
	evReasoning  = "SECRET_REASONING_SENTINEL"
	evRefusal    = "SECRET_REFUSAL_SENTINEL"
	evModelText  = "SECRET_MODEL_TEXT_SENTINEL"
	evDeltaArgs  = "SECRET_DELTA_ARGS_SENTINEL"
	evStatusText = "SECRET_STATUS_SUMMARY_SENTINEL"
	evErr        = "SECRET_ERROR_TEXT_SENTINEL"
	evOpaque     = "SECRET_OPAQUE_PRIVATE_SENTINEL"
	evEvidence   = "SECRET_EVIDENCE_SENTINEL"
)

var eventSentinels = []string{evUserText, evRootInstr, evDelta, evReasoning, evRefusal, evModelText, evDeltaArgs,
	evStatusText, evErr, evOpaque, evEvidence}

func assertEventSummarySafe(t testing.TB, got string) {
	t.Helper()
	for _, s := range eventSentinels {
		if strings.Contains(got, s) {
			t.Errorf("summary leaks %s: %q", s, got)
		}
	}
	if strings.ContainsAny(got, "\n\r\u2028\u2029") {
		t.Errorf("summary spans lines: %q", got)
	}
}

func TestEventSummaryZeroAndUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		ev   sessionruntime.Event
		want string
	}{
		"zero":            {sessionruntime.Event{}, "committed payload=missing"},
		"unknown":         {sessionruntime.Event{Kind: 42}, "EventKind(42)"},
		"negative":        {sessionruntime.Event{Kind: -1}, "EventKind(-1)"},
		"missing payload": {sessionruntime.Event{Kind: sessionruntime.EventRunEnded}, "run-ended payload=missing"},
		"mismatched payload": {sessionruntime.Event{Kind: sessionruntime.EventReloaded,
			RunStage: &sessionruntime.RunStageEvent{Stage: sessionruntime.RunStageTools}}, "reloaded payload=missing"},
		"unknown kind with payload": {sessionruntime.Event{Kind: 9, ModelProgress: &sessionruntime.ModelProgressEvent{
			Progress: modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Text: evDelta}}}}, "EventKind(9)"},
	} {
		t.Run(name, func(t *testing.T) {
			got := tc.ev.Summary()
			if got != tc.want {
				t.Fatalf("Summary = %q; want %q", got, tc.want)
			}
			assertEventSummarySafe(t, got)
		})
	}
}

func TestEventSummaryNilPayloadEveryKind(t *testing.T) {
	for _, kind := range []sessionruntime.EventKind{sessionruntime.EventCommitted, sessionruntime.EventReloaded, sessionruntime.EventModelProgress,
		sessionruntime.EventProvisionalTruncated, sessionruntime.EventProvisionalDiscarded, sessionruntime.EventRunStage,
		sessionruntime.EventRunPaused, sessionruntime.EventRunEnded} {
		t.Run(kind.String(), func(t *testing.T) {
			if got, want := (sessionruntime.Event{Kind: kind}).Summary(), kind.String()+" payload=missing"; got != want {
				t.Fatalf("Summary = %q; want %q", got, want)
			}
		})
	}
}

func TestEventSummaryTokenQuotingAndTruncation(t *testing.T) {
	ended := func(reason session.RunEndedReason) string {
		return sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{
			Result: sessionruntime.RunResult{EndReason: reason}}}.Summary()
	}
	const prefix = "run-ended run=none result-stage="
	if got := ended("bad\nreason"); !strings.HasSuffix(got, ` end-reason="bad\nreason"`) || strings.ContainsAny(got, "\n\r") {
		t.Errorf("quoted summary = %q", got)
	}
	// 1+2*40 bytes: byte 64 is a continuation byte, so truncation backs off to 63.
	got := ended(session.RunEndedReason("x" + strings.Repeat("é", 40)))
	if !utf8.ValidString(got) || !strings.HasSuffix(got, ` end-reason="x`+strings.Repeat("é", 31)+`"...`) || !strings.HasPrefix(got, prefix) {
		t.Errorf("truncated summary = %q", got)
	}
}

// TestEventSummaryAllKinds exercises every EventKind, live where the runtime
// produces it and hand-built otherwise, with sentinels in every payload field.
func TestEventSummaryAllKinds(t *testing.T) {
	sc := newScripted()
	p := newPrepared(t, sc, nil)
	sid := p.sid.String()
	run1 := sid + ":run:1"
	req1 := run1 + ":req:1"
	_, sub := subscribe(t, p.rt, sessionruntime.SubscribeOptions{})
	seen := map[sessionruntime.EventKind]bool{}
	check := func(ev sessionruntime.Event, want string) {
		t.Helper()
		seen[ev.Kind] = true
		got := ev.Summary()
		assertEventSummarySafe(t, got)
		if got != want {
			t.Errorf("%v summary = %q; want %q", ev.Kind, got, want)
		}
	}

	// EventCommitted (out of band): sequence numbers and counts only.
	before := p.snapshot(t).Head().Sequence
	if _, err := commitRoot(p.rt, evRootInstr); err != nil {
		t.Fatal(err)
	}
	ev := requireEvents(t, sub, committed)[0]
	check(ev, fmt.Sprintf("committed prev=%d head=%d source=out-of-band new-records=1 records=%d", before, before+1, ev.Committed.Snapshot.RecordCount()))

	// EventReloaded, after an independent writer makes the runtime stale.
	p.commitBehind(t, p.sid)
	if _, err := commitRoot(p.rt, "stale"); !errors.Is(err, session.ErrConflict) {
		t.Fatalf("stale commit = %v", err)
	}
	if err := p.rt.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev = requireEvents(t, sub, reloaded)[0]
	reloadedHead := ev.Reloaded.Snapshot.Head().Sequence
	check(ev, fmt.Sprintf("reloaded head=%d records=%d", reloadedHead, ev.Reloaded.Snapshot.RecordCount()))

	// Live run: stage, committed (run source), progress, ended.
	run := startRun(t, p.rt, userRun(evUserText))
	var live []sessionruntime.Event
	live = append(live, requireEvents(t, sub, runStart...)...)
	for _, d := range []modelexec.Progress{
		{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentReasoning, Text: evDelta}},
		{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 1, ProviderCallID: "c1", Name: "read", Arguments: []byte(evDeltaArgs)}},
		{UsageSnapshot: &session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{Counters: session.UsageCounters{Input: new(int64(4))}}}}},
		{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream, Summary: evStatusText}},
	} {
		sc.emit(t, d)
		live = append(live, requireEvents(t, sub, progress)...)
	}
	for i, want := range []string{
		"model-progress run=" + run1 + " request=" + req1 + " content-delta item=0 part=0 kind=reasoning bytes=" + fmt.Sprint(len(evDelta)),
		"model-progress run=" + run1 + " request=" + req1 + " call-delta item=1 provider-call-id=\"c1\" name=\"read\" arg-bytes=" + fmt.Sprint(len(evDeltaArgs)),
		"model-progress run=" + run1 + " request=" + req1 + " usage-snapshot state=active buckets=1 [in=4]",
		"model-progress run=" + run1 + " request=" + req1 + " status phase=waiting-upstream",
	} {
		check(live[4+i], want)
	}
	check(live[0], "run-stage run=none request=none stage=request-commit")
	check(live[2], "run-stage run="+run1+" request="+req1+" stage=admission")
	if k := live[1].Committed; k == nil || k.Source != sessionruntime.CommitSourceRun {
		t.Fatalf("live[1] = %+v; want a run commit", live[1])
	}
	check(live[1], fmt.Sprintf("committed prev=%d head=%d source=run new-records=%d records=%d", reloadedHead, reloadedHead+1, recordsIn(t, live[1].Committed), live[1].Committed.Snapshot.RecordCount()))

	sc.finish(t, modelexec.Outcome{Response: &session.ModelResponse{Terminal: session.ResponseTerminalNormal, ProviderStopReason: new("stop"),
		Items: []session.ResponseItem{
			{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: []session.ContentPart{{Text: new(evReasoning)}}}},
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new(evModelText)}}}},
			{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: []session.ContentPart{{Text: new(evRefusal)}}}}},
		Evidence: &session.ObservedEvidence{Detail: new(evEvidence)},
		Private:  &session.OpaqueProviderData{Producer: "p", Format: "f", Version: 1, Data: []byte(evOpaque)}}}, nil)
	res, err := run.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	resolved := requireEvents(t, sub, runResolved...)
	for _, e := range resolved {
		switch e.Kind {
		case sessionruntime.EventRunStage:
			check(e, "run-stage run="+run1+" request="+req1+" stage="+e.RunStage.Stage.String())
		case sessionruntime.EventRunEnded:
			check(e, "run-ended run="+run1+" result-stage=completed model-steps=1 tool-calls=0 end-reason=completed terminal=normal")
		default:
			assertEventSummarySafe(t, e.Summary())
		}
	}
	if res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run = %+v", res)
	}

	// Kinds the happy path does not produce are built by hand.
	runID, _ := session.NewRunID(p.sid, 1)
	reqID, _ := session.NewModelRequestID(runID, 1)
	paused := sessionruntime.Event{Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{RunID: runID,
		Stage: sessionruntime.RunStageOutcomeCommit, Err: errors.New(evErr), Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageOutcomeCommit,
			RunID: runID, ModelSteps: 2, ToolCalls: 3, ResponseTerminal: session.ResponseTerminalNormal, ReloadRequired: true}}}
	check(paused, "run-paused run="+run1+" stage=outcome-commit result-stage=outcome-commit model-steps=2 tool-calls=3 terminal=normal reload-required=true err=true")
	failed := sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{Err: errors.New(evErr),
		Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageCloseout, EndReason: session.RunEndedError, FailureClass: session.InvocationFailureTransport}}}
	check(failed, "run-ended run=none result-stage=closeout model-steps=0 tool-calls=0 end-reason=error failure-class=transport err=true")
	check(sessionruntime.Event{Kind: sessionruntime.EventProvisionalTruncated, ProvisionalTruncated: &sessionruntime.ProvisionalTruncatedEvent{RunID: runID, RequestID: reqID}},
		"provisional-truncated run="+run1+" request="+req1)
	check(sessionruntime.Event{Kind: sessionruntime.EventProvisionalDiscarded, ProvisionalDiscarded: &sessionruntime.ProvisionalDiscardedEvent{RunID: runID, RequestID: reqID}},
		"provisional-discarded run="+run1+" request="+req1)
	check(sessionruntime.Event{Kind: sessionruntime.EventRunStage, RunStage: &sessionruntime.RunStageEvent{Stage: sessionruntime.RunStage(99)}},
		"run-stage run=none request=none stage=RunStage(99)")
	check(sessionruntime.Event{Kind: sessionruntime.EventModelProgress, ModelProgress: &sessionruntime.ModelProgressEvent{RunID: runID, RequestID: reqID,
		Progress: modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: evDelta}}}},
		"model-progress run="+run1+" request="+req1+" content-delta item=0 part=0 kind=output bytes="+fmt.Sprint(len(evDelta)))
	check(sessionruntime.Event{Kind: sessionruntime.EventCommitted, Committed: &sessionruntime.CommittedEvent{Source: sessionruntime.CommitSource(5), ReloadRequired: true}},
		"committed prev=none head=none source=CommitSource(5) records=0 reload-required=true")

	for _, kind := range []sessionruntime.EventKind{sessionruntime.EventCommitted, sessionruntime.EventReloaded, sessionruntime.EventModelProgress,
		sessionruntime.EventProvisionalTruncated, sessionruntime.EventProvisionalDiscarded, sessionruntime.EventRunStage,
		sessionruntime.EventRunPaused, sessionruntime.EventRunEnded} {
		if !seen[kind] {
			t.Errorf("EventKind %v not covered", kind)
		}
	}
}

func TestEventIsNotStringer(t *testing.T) {
	var e any = sessionruntime.Event{}
	if _, ok := e.(fmt.Stringer); ok {
		t.Fatal("Event implements fmt.Stringer; payloads must not render implicitly")
	}
}
