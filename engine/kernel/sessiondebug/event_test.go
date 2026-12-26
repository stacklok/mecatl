package sessiondebug_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiondebug"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

func progressEvent(p modelexec.Progress) sessionruntime.Event {
	return sessionruntime.Event{Kind: sessionruntime.EventModelProgress, ModelProgress: &sessionruntime.ModelProgressEvent{Progress: p}}
}

func TestEventCommittedExpandsNewRecords(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{}
	last := len(f.heads) - 1
	tests := []struct {
		name string
		prev history.CommitRef
		from int // first expected record index
	}{
		{"last commit", f.heads[last-1], f.snapshot.RecordCount() - 2},
		{"whole history", history.CommitRef{}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev := sessionruntime.Event{Kind: sessionruntime.EventCommitted, Committed: &sessionruntime.CommittedEvent{
				PrevHead: tc.prev, Snapshot: f.snapshot, Source: sessionruntime.CommitSourceOutOfBand}}
			want := ev.Summary()
			for i := tc.from; i < f.snapshot.RecordCount(); i++ {
				want += "\n  " + strings.ReplaceAll(r.Record(f.snapshot.RecordAt(i)), "\n", "\n  ")
			}
			if got := r.Event(ev); got != want {
				t.Errorf("Event = %q\nwant %q", got, want)
			}
		})
	}
	t.Run("expansion content", func(t *testing.T) {
		ev := sessionruntime.Event{Kind: sessionruntime.EventCommitted, Committed: &sessionruntime.CommittedEvent{
			PrevHead: f.heads[last-1], Snapshot: f.snapshot}}
		got := r.Event(ev)
		for _, want := range []string{"\n  usage id=", " state=withdrawn buckets=0", "\n  run-ended run=", "\n    explanation: \"" + sentEnding + `"`} {
			if !strings.Contains(got, want) {
				t.Errorf("Event missing %q in %q", want, got)
			}
		}
	})
}

func TestEventCommittedRecoverySource(t *testing.T) {
	f := newFixture(t)
	r := sessiondebug.Renderer{}
	last := len(f.heads) - 1
	// The last two commits hold a tool disposition, usage records and the run end.
	prev := f.heads[last-2]
	ev := sessionruntime.Event{Kind: sessionruntime.EventCommitted, Committed: &sessionruntime.CommittedEvent{
		PrevHead: prev, Snapshot: f.snapshot, Source: sessionruntime.CommitSourceRecovery}}
	wantHeader := fmt.Sprintf("committed seq=%d->%d source=recovery +4 records (total=%d)", prev.Sequence, f.heads[last].Sequence, f.snapshot.RecordCount())
	got := r.Event(ev)
	header, body, _ := strings.Cut(got, "\n")
	if header != wantHeader {
		t.Errorf("header = %q; want %q", header, wantHeader)
	}
	want := wantHeader
	for i := f.snapshot.RecordCount() - 4; i < f.snapshot.RecordCount(); i++ {
		want += "\n  " + strings.ReplaceAll(r.Record(f.snapshot.RecordAt(i)), "\n", "\n  ")
	}
	if got != want {
		t.Errorf("Event = %q\nwant %q", got, want)
	}
	for _, sub := range []string{"\n  tool-disposition ", "\n  run-ended run=", "\n    explanation: \"" + sentEnding + `"`} {
		if !strings.Contains("\n"+body, sub) {
			t.Errorf("Event body missing %q in %q", sub, body)
		}
	}
}

func TestEventCommittedUnreadableRange(t *testing.T) {
	f := newFixture(t)
	for name, c := range map[string]*sessionruntime.CommittedEvent{
		"invalid prev head": {PrevHead: history.CommitRef{Sequence: -1}, Snapshot: f.snapshot},
		"zero snapshot":     {Snapshot: session.Snapshot{}},
	} {
		t.Run(name, func(t *testing.T) {
			ev := sessionruntime.Event{Kind: sessionruntime.EventCommitted, Committed: c}
			got := (sessiondebug.Renderer{}).Event(ev)
			if want := ev.Summary() + "\n  records: <unreadable: \""; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "\">") {
				t.Errorf("Event = %q; want prefix %q and a closing >", got, want)
			}
		})
	}
}

func TestEventReloaded(t *testing.T) {
	f := newFixture(t)
	ev := sessionruntime.Event{Kind: sessionruntime.EventReloaded, Reloaded: &sessionruntime.ReloadedEvent{Snapshot: f.snapshot}}
	if got := (sessiondebug.Renderer{}).Event(ev); got != ev.Summary() {
		t.Errorf("Event = %q; want Summary %q", got, ev.Summary())
	}
}

func TestEventModelProgress(t *testing.T) {
	next := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	usage := session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{Counters: session.UsageCounters{Input: new(int64(3))}}}}
	tests := []struct {
		name string
		p    modelexec.Progress
		want string
	}{
		{"content delta", modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: 1, PartIndex: 2, Kind: session.ResponseContentReasoning, Text: "he\nllo"}},
			`model-progress content-delta item=1 part=2 kind=reasoning text="he\nllo"`},
		{"content delta empty", modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: 0, PartIndex: 0, Kind: session.ResponseContentOutput}},
			`model-progress content-delta item=0 part=0 kind=output`},
		{"call delta", modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a"`)}},
			`model-progress call-delta item=3 provider-call-id="c1" name="read" arguments="{\"a\""`},
		{"call delta empty args", modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 0, ProviderCallID: "c1", Name: "read"}},
			`model-progress call-delta item=0 provider-call-id="c1" name="read"`},
		{"usage snapshot", modelexec.Progress{UsageSnapshot: &usage},
			`model-progress usage-snapshot state=active [in=3]`},
		{"status", modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1, MaxAttempts: 3,
			FailureClass: session.InvocationFailureTransport, HTTPStatus: 503, NextAttemptAt: next, Summary: "retry soon"}},
			`model-progress status phase=waiting-retry attempt=1 max-attempts=3 class=transport http=503 next=2026-01-02T03:04:05.000000006Z summary="retry soon"`},
		{"status without summary", modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}},
			`model-progress status phase=cleared`},
		{"unset progress", modelexec.Progress{}, `model-progress progress(unset)`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := (sessiondebug.Renderer{}).Event(progressEvent(tc.p)); got != tc.want {
				t.Errorf("Event =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
	t.Run("call delta truncated includes arg-bytes", func(t *testing.T) {
		ev := progressEvent(modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{
			ItemIndex: 1, ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"topic":"kernel-smoke"}`),
		}})
		want := `model-progress call-delta item=1 provider-call-id="c1" name="read" arg-bytes=24 arguments="{\"topic\":\""...`
		if got := (sessiondebug.Renderer{MaxTextBytes: 10}).Event(ev); got != want {
			t.Errorf("Event = %q; want %q", got, want)
		}
	})
}

func TestEventRunKinds(t *testing.T) {
	f := newFixture(t)
	runID, err := session.NewRunID(f.snapshot.SessionID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	reqID, err := session.NewModelRequestID(runID, 2)
	if err != nil {
		t.Fatal(err)
	}
	r := sessiondebug.Renderer{}
	boom := errors.New("boom\nbad")
	tests := []struct {
		name string
		ev   sessionruntime.Event
		want string
	}{
		{"provisional truncated", sessionruntime.Event{Kind: sessionruntime.EventProvisionalTruncated, ProvisionalTruncated: &sessionruntime.ProvisionalTruncatedEvent{RunID: runID, RequestID: reqID}},
			"provisional-truncated request=run:1:req:2"},
		{"provisional discarded", sessionruntime.Event{Kind: sessionruntime.EventProvisionalDiscarded, ProvisionalDiscarded: &sessionruntime.ProvisionalDiscardedEvent{RunID: runID, RequestID: reqID}},
			"provisional-discarded request=run:1:req:2"},
		{"run stage unset ids", sessionruntime.Event{Kind: sessionruntime.EventRunStage, RunStage: &sessionruntime.RunStageEvent{Stage: sessionruntime.RunStageInvoke}},
			"run-stage stage=invoke"},
		{"run stage scoped ids", sessionruntime.Event{Kind: sessionruntime.EventRunStage, RunStage: &sessionruntime.RunStageEvent{RunID: runID, RequestID: reqID, Stage: sessionruntime.RunStageInvoke}},
			"run-stage stage=invoke request=run:1:req:2"},
		{"run paused", sessionruntime.Event{Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{RunID: runID, Stage: sessionruntime.RunStageOutcomeCommit, Err: boom}},
			`run-paused stage=outcome-commit result-stage=initial model-steps=0 tool-calls=0 err=true run=run:1 error="boom\nbad"`},
		{"run paused without error", sessionruntime.Event{Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{Stage: sessionruntime.RunStageOutcomeCommit}},
			`run-paused stage=outcome-commit result-stage=initial model-steps=0 tool-calls=0`},
		{"run ended", sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{RunID: runID,
			Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageCompleted, ModelSteps: 2, ToolCalls: 1}, Err: boom}},
			`run-ended result-stage=completed model-steps=2 tool-calls=1 err=true run=run:1 error="boom\nbad"`},
		{"run ended without error", sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{
			Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageCompleted, ModelSteps: 2, ToolCalls: 1}}},
			`run-ended result-stage=completed model-steps=2 tool-calls=1`},
		{"commit status run request", sessionruntime.Event{Kind: sessionruntime.EventCommitStatus, CommitStatus: &sessionruntime.CommitStatusEvent{
			Source: sessionruntime.CommitSourceRun, RunID: runID, RequestID: reqID, Stage: sessionruntime.RunStageOutcomeCommit,
			Status: sessionruntime.CommitStatus{
				Phase: sessionruntime.CommitStatusWaitingRetry, Attempt: 2, MaxAttempts: 4,
				NextAttemptAt: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
				Proposal:      history.CommitRef{Sequence: 7},
			},
		}}, `commit-status phase=waiting-retry attempt=2 max-attempts=4 next=2026-01-02T03:04:05.000000006Z proposal=7 source=run stage=outcome-commit request=run:1:req:2`},
		{"commit status run only", sessionruntime.Event{Kind: sessionruntime.EventCommitStatus, CommitStatus: &sessionruntime.CommitStatusEvent{
			Source: sessionruntime.CommitSourceRun, RunID: runID, Stage: sessionruntime.RunStageCloseout,
			Status: sessionruntime.CommitStatus{Phase: sessionruntime.CommitStatusRetrying, Attempt: 3, Proposal: history.CommitRef{Sequence: 11}},
		}}, `commit-status phase=retrying attempt=3 proposal=11 source=run stage=closeout run=run:1`},
		{"commit status out-of-band cleared", sessionruntime.Event{Kind: sessionruntime.EventCommitStatus, CommitStatus: &sessionruntime.CommitStatusEvent{
			Source: sessionruntime.CommitSourceOutOfBand,
			Status: sessionruntime.CommitStatus{Phase: sessionruntime.CommitStatusCleared},
		}}, `commit-status phase=cleared source=out-of-band`},
		{"commit status recovery", sessionruntime.Event{Kind: sessionruntime.EventCommitStatus, CommitStatus: &sessionruntime.CommitStatusEvent{
			Source: sessionruntime.CommitSourceRecovery, RunID: runID, Stage: sessionruntime.RunStageInitial,
			Status: sessionruntime.CommitStatus{Phase: sessionruntime.CommitStatusRetrying, Attempt: 1, Proposal: history.CommitRef{Sequence: 5}},
		}}, `commit-status phase=retrying attempt=1 proposal=5 source=recovery run=run:1`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Event(tc.ev); got != tc.want {
				t.Errorf("Event = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestEventWorkAbandoned(t *testing.T) {
	f := newFixture(t)
	runID, err := session.NewRunID(f.snapshot.SessionID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	reqID, err := session.NewModelRequestID(runID, 1)
	if err != nil {
		t.Fatal(err)
	}
	callID, err := session.NewRequestedCallID(reqID, 2)
	if err != nil {
		t.Fatal(err)
	}
	abandoned := func(w sessionruntime.AbandonedWork) sessionruntime.Event {
		return sessionruntime.Event{Kind: sessionruntime.EventWorkAbandoned, WorkAbandoned: &sessionruntime.WorkAbandonedEvent{Work: w}}
	}
	r := sessiondebug.Renderer{}
	tests := []struct {
		name string
		ev   sessionruntime.Event
		want string
	}{
		{"model", abandoned(sessionruntime.AbandonedWork{RunID: runID, RequestID: reqID,
			Kind: sessionruntime.AbandonedWorkModel, Reason: sessionruntime.AbandonSettlementTimeout, Elapsed: 1500 * time.Millisecond}),
			"work-abandoned kind=model reason=settlement-timeout elapsed=1.5s request=run:1:req:1"},
		{"tool", abandoned(sessionruntime.AbandonedWork{RunID: runID, RequestID: reqID, CallID: callID,
			Kind: sessionruntime.AbandonedWorkTool, Reason: sessionruntime.AbandonShutdownDrain, Elapsed: 2 * time.Second}),
			"work-abandoned kind=tool reason=shutdown-drain elapsed=2s call=run:1:req:1:call:2"},
		{"run only", abandoned(sessionruntime.AbandonedWork{RunID: runID}),
			"work-abandoned kind=model reason=settlement-timeout elapsed=0s run=run:1"},
		{"nil payload", sessionruntime.Event{Kind: sessionruntime.EventWorkAbandoned}, "work-abandoned payload=missing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Event(tc.ev); got != tc.want {
				t.Errorf("Event = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestEventAllKindsHandleMissingAndUnknown covers all ten kinds with a nil
// payload, the zero Event and an unknown kind.
func TestEventAllKindsHandleMissingAndUnknown(t *testing.T) {
	r := sessiondebug.Renderer{}
	for k := sessionruntime.EventCommitted; k <= sessionruntime.EventWorkAbandoned; k++ {
		ev := sessionruntime.Event{Kind: k}
		if got, want := r.Event(ev), k.String()+" payload=missing"; got != want {
			t.Errorf("Event(%v, nil payload) = %q; want %q", k, got, want)
		}
	}
	if got, want := r.Event(sessionruntime.Event{}), "committed payload=missing"; got != want {
		t.Errorf("zero Event = %q; want %q", got, want)
	}
	if got, want := r.Event(sessionruntime.Event{Kind: 99}), "EventKind(99)"; got != want {
		t.Errorf("unknown Event = %q; want %q", got, want)
	}
}
