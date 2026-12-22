package session

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

func TestRunEnded(t *testing.T) {
	v := RunEnded{RunID: 1, Reason: RunEndedInterrupted}
	if err := v.Validate(); err != nil {
		t.Fatal(err)
	}
	r, err := newRunEndedRecord(v, allocatedRun(t, testSessionID(t), 1), testLimits())
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode[sessionformat.RunEnded](r.format().Payload, testLimits())
	if err != nil || got.RunID != 1 || !v.Equal(v.Clone()) {
		t.Fatalf("interruption roundtrip: %v", err)
	}
	if (RunEnded{}).Validate() == nil {
		t.Fatal("zero interruption validated")
	}
	r, err = newRunEndedRecord(RunEnded{}, RunID{}, testLimits())
	if !errors.Is(err, codec.ErrInvalidData) || r != nil {
		t.Fatalf("zero interruption record: %v", err)
	}
}

func TestRunEndedCancelledAndInterruptedAreDistinct(t *testing.T) {
	if RunEndedCancelled == RunEndedInterrupted || RunEndedCancelled != "cancelled" || RunEndedInterrupted != "interrupted" {
		t.Fatal("cancelled and interrupted labels must be distinct stable strings")
	}
	for _, reason := range []RunEndedReason{RunEndedCancelled, RunEndedInterrupted} {
		for _, bulk := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bulk=%t", reason, bulk), func(t *testing.T) {
				v := RunEnded{RunID: 1, Reason: reason, BulkToolCloseout: bulk}
				if err := v.Validate(); err != nil {
					t.Fatal(err)
				}
				r, err := newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: bulk}, allocatedRun(t, testSessionID(t), 1), testLimits())
				if err != nil {
					t.Fatal(err)
				}
				got, err := codec.Decode[sessionformat.RunEnded](r.format().Payload, testLimits())
				if err != nil || !got.Equal(v) {
					t.Fatalf("roundtrip: %v", err)
				}
			})
		}
	}
	for _, reason := range []RunEndedReason{"", "canceled", "Cancelled"} {
		if _, err := newRunEndedRecord(RunEnded{Reason: reason}, allocatedRun(t, testSessionID(t), 1), testLimits()); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("reason %q: %v", reason, err)
		}
	}
}

func TestCaptureFailureEvidenceViewScopePresenceAndOwnership(t *testing.T) {
	s := interactionFixture(t, "pending")
	pending := s.state.view.lifecycle.pending
	input, output := int64(0), int64(1)
	model := "model"
	interactionSubmit(t, s, func(b *SessionCommit) {
		usageRecord, err := b.AddUsage(nil, &pending, UsagePurposeMain, UsageReport{State: UsageReportActive, Buckets: []UsageBucket{{Counters: UsageCounters{Input: &input, Output: &output}, SelectedModel: &model}}})
		interactionCheck(t, err)
		if usageRecord == (UsageID{}) {
			t.Fatal("missing usage identity")
		}
		interactionCheck(t, b.AddRunEnded(pending.runID, RunEnded{
			Reason: RunEndedCaptureFailed,
			Capture: &CaptureFailureEvidence{
				RequestID: pending.RunRelative(),
				Evidence:  &ObservedEvidence{Detail: new(""), Correlation: new("correlation")},
			},
		}))
	})
	input, model = 99, "changed"
	ending, ok := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 1).RunEnded()
	if !ok {
		t.Fatal("missing ending")
	}
	capture, ok := ending.Capture()
	if !ok || capture.RequestID() != pending || capture.RequestID().RunID() != ending.RunID() {
		t.Fatal("capture scope")
	}
	evidence, ok := capture.Evidence()
	if !ok {
		t.Fatal("missing evidence")
	}
	if detail, ok := evidence.Detail(); !ok || detail != "" {
		t.Fatal("empty detail presence")
	}
	if correlation, ok := evidence.Correlation(); !ok || correlation != "correlation" {
		t.Fatal("correlation")
	}
	usageRecord, ok := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 2).Usage()
	if !ok {
		t.Fatal("missing usage")
	}
	usage := usageRecord.Report().Buckets().At(0).Counters()
	if got, ok := usage.Input(); !ok || got != 0 {
		t.Fatal("input presence")
	}
	if got, ok := usage.Output(); !ok || got != 1 {
		t.Fatal("output")
	}
	if _, ok := usage.CacheRead(); ok {
		t.Fatal("absent cache read")
	}
	if got, ok := usageRecord.Report().Buckets().At(0).SelectedModel(); !ok || got != "model" {
		t.Fatal("usage model")
	}
	exported := usageRecord.Report().MutableClone()
	*exported.Buckets[0].Counters.Output = 99
	*exported.Buckets[0].SelectedModel = "changed"
	if got, _ := usage.Output(); got != 1 {
		t.Fatal("usage export aliases counter")
	}
	if got, _ := usageRecord.Report().Buckets().At(0).SelectedModel(); got != "model" {
		t.Fatal("usage export aliases label")
	}

	interactionSubmit(t, s, func(b *SessionCommit) { _, err := b.StartRun(); interactionCheck(t, err) })
	interactionSubmit(t, s, func(b *SessionCommit) { interactionCheck(t, b.EndRun(RunEndedInterrupted)) })
	absentEnding, ok := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 1).RunEnded()
	if !ok {
		t.Fatal("missing minimal ending")
	}
	if capture, ok := absentEnding.Capture(); ok || capture.RequestID() != (ModelRequestID{}) {
		t.Fatal("absent capture")
	}

	var zero RunEndedView
	if capture, ok := zero.Capture(); ok || capture.RequestID() != (ModelRequestID{}) {
		t.Fatal("zero capture")
	}
}
