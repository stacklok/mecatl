package sessiondebug_test

import (
	"errors"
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
			`model-progress run=none request=none content-delta item=1 part=2 kind=reasoning bytes=6 text="he\nllo"`},
		{"call delta", modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "c1", Name: "read", Arguments: []byte(`{"a"`)}},
			`model-progress run=none request=none call-delta item=3 provider-call-id="c1" name="read" arg-bytes=4 arguments="{\"a\""`},
		{"usage snapshot", modelexec.Progress{UsageSnapshot: &usage},
			`model-progress run=none request=none usage-snapshot state=active buckets=1 [in=3]`},
		{"status", modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 1, MaxAttempts: 3,
			FailureClass: session.InvocationFailureTransport, HTTPStatus: 503, NextAttemptAt: next, Summary: "retry soon"}},
			`model-progress run=none request=none status phase=waiting-retry attempt=1 max-attempts=3 class=transport http=503 next=2026-01-02T03:04:05.000000006Z summary="retry soon"`},
		{"status without summary", modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}},
			`model-progress run=none request=none status phase=cleared`},
		{"unset progress", modelexec.Progress{}, `model-progress run=none request=none progress(unset)`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := (sessiondebug.Renderer{}).Event(progressEvent(tc.p)); got != tc.want {
				t.Errorf("Event =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

func TestEventRunKinds(t *testing.T) {
	r := sessiondebug.Renderer{}
	boom := errors.New("boom\nbad")
	tests := []struct {
		name string
		ev   sessionruntime.Event
		want string
	}{
		{"provisional truncated", sessionruntime.Event{Kind: sessionruntime.EventProvisionalTruncated, ProvisionalTruncated: &sessionruntime.ProvisionalTruncatedEvent{}},
			"provisional-truncated run=none request=none"},
		{"provisional discarded", sessionruntime.Event{Kind: sessionruntime.EventProvisionalDiscarded, ProvisionalDiscarded: &sessionruntime.ProvisionalDiscardedEvent{}},
			"provisional-discarded run=none request=none"},
		{"run stage", sessionruntime.Event{Kind: sessionruntime.EventRunStage, RunStage: &sessionruntime.RunStageEvent{Stage: sessionruntime.RunStageInvoke}},
			"run-stage run=none request=none stage=invoke"},
		{"run paused", sessionruntime.Event{Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{Stage: sessionruntime.RunStageOutcomeCommit, Err: boom}},
			`run-paused run=none stage=outcome-commit result-stage=initial model-steps=0 tool-calls=0 err=true error="boom\nbad"`},
		{"run paused without error", sessionruntime.Event{Kind: sessionruntime.EventRunPaused, RunPaused: &sessionruntime.RunPausedEvent{Stage: sessionruntime.RunStageOutcomeCommit}},
			`run-paused run=none stage=outcome-commit result-stage=initial model-steps=0 tool-calls=0`},
		{"run ended", sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{
			Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageCompleted, ModelSteps: 2, ToolCalls: 1}, Err: boom}},
			`run-ended run=none result-stage=completed model-steps=2 tool-calls=1 err=true error="boom\nbad"`},
		{"run ended without error", sessionruntime.Event{Kind: sessionruntime.EventRunEnded, RunEnded: &sessionruntime.RunEndedEvent{
			Result: sessionruntime.RunResult{Stage: sessionruntime.RunStageCompleted, ModelSteps: 2, ToolCalls: 1}}},
			`run-ended run=none result-stage=completed model-steps=2 tool-calls=1`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Event(tc.ev); got != tc.want {
				t.Errorf("Event = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestEventAllKindsHandleMissingAndUnknown covers all eight kinds with a nil
// payload, the zero Event and an unknown kind.
func TestEventAllKindsHandleMissingAndUnknown(t *testing.T) {
	r := sessiondebug.Renderer{}
	for k := sessionruntime.EventCommitted; k <= sessionruntime.EventRunEnded; k++ {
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
