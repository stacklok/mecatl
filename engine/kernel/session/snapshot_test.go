package session_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

func TestSnapshotZeroKindsAndIndexBounds(t *testing.T) {
	var zero session.Snapshot
	if zero.SessionID() != (sessionid.SessionID{}) || zero.Head() != (history.CommitRef{}) || zero.Created() || zero.ActiveRun() != (session.RunID{}) || zero.RunCount() != 0 || zero.RecordCount() != 0 {
		t.Fatal("zero snapshot")
	}
	var run session.RunView
	var input session.UserInputView
	var record session.RecordView
	if run.ID() != (session.RunID{}) || run.RecordCount() != 0 || input.ID() != (session.UserInputID{}) || input.Parts().Len() != 0 || record.Kind() != "" || record.KindVersion() != 0 {
		t.Fatal("zero child handle")
	}
	h := newSessionHistory(t)
	s := boundSession(t, h, sessionPolicy())
	s = loadRecords(t, h, s, createdRecord(t), startRecord(t, 1), inputRecord(t, 1), closeoutRecord(t, 1), startRecord(t, 2))
	v := s.Snapshot()
	for i := 0; i < v.RecordCount(); i++ {
		r := v.RecordAt(i)
		created, c := r.Created()
		started, st := r.RunStarted()
		user, u := r.UserInput()
		interrupted, in := r.RunEnded()
		if c != (i == 0) || st != (i == 1 || i == 4) || u != (i == 2) || in != (i == 3) {
			t.Fatal("wrong-kind access indistinguishable")
		}
		if c && created.SessionID() != v.SessionID() {
			t.Fatal("created scope")
		}
		if st {
			position := 0
			if i == 4 {
				position = 1
			}
			if started.ID() != v.RunAt(position).ID() {
				t.Fatal("start scope")
			}
		}
		if u && user.ID() != lookupInput(t, v, v.RunAt(0).ID(), 1).ID() {
			t.Fatal("typed input identity")
		}
		if in && interrupted.RunID() != v.RunAt(0).ID() {
			t.Fatal("interruption scope")
		}
		version := int64(1)
		if r.KindVersion() != version {
			t.Fatal("version")
		}
		want := r.MutableClone()
		dto := r.MutableClone()
		clear(dto.Payload)
		dto.Kind = "changed"
		dto.KindVersion = 9
		if !v.RecordAt(i).MutableClone().Equal(want) || v.RecordAt(i).KindVersion() != version {
			t.Fatal("raw export aliases")
		}
	}
	if _, ok := record.Created(); ok {
		t.Fatal("zero created")
	}
	if _, ok := record.UserInput(); ok {
		t.Fatal("zero input")
	}
	if _, ok := record.RunStarted(); ok {
		t.Fatal("zero start")
	}
	if _, ok := record.RunEnded(); ok {
		t.Fatal("zero interruption")
	}
	if !userInputsMatch(v, v.RunAt(1).ID(), 0) || v.RunAt(1).RecordCount() != 1 {
		t.Fatal("zero-input active run")
	}
	emptyRun := v.RunAt(1)
	b := beginBatch(t, s)
	added := batchInput(t, b, emptyRun.ID(), []byte{0xff, 0, 'x'})
	mustBatch(t, b.EndRun(session.RunEndedInterrupted))
	successor := batchRun(t, b)
	submitBatch(t, s, b)
	latest := s.Snapshot()
	if added != allocatedInput(t, emptyRun.ID(), 1) || latest.RecordCount() != v.RecordCount()+3 || latest.ActiveRun() != successor || !userInputsMatch(latest, emptyRun.ID(), 1) || latest.RunAt(latest.RunCount()-1).ID() != successor {
		t.Fatal("same-owner append did not publish input/closeout/successor")
	}
	if !userInputsMatch(v, emptyRun.ID(), 0) || emptyRun.RecordCount() != 1 || !userInputsMatch(v, v.RunAt(1).ID(), 0) || v.ActiveRun() != emptyRun.ID() {
		t.Fatal("old zero-input active handle changed after later input/closeout/successor")
	}
	for name, access := range map[string]func(){
		"zero run": func() { zero.RunAt(0) }, "zero record": func() { zero.RecordAt(0) },
		"negative run": func() { v.RunAt(-1) }, "run end": func() { v.RunAt(v.RunCount()) },
		"negative record": func() { v.RecordAt(-1) }, "record end": func() { v.RecordAt(v.RecordCount()) },
		"negative run record": func() { v.RunAt(0).RecordAt(-1) }, "run record end": func() { v.RunAt(0).RecordAt(v.RunAt(0).RecordCount()) },
		"zero run record": func() { run.RecordAt(0) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("out-of-bounds access did not panic")
				}
			}()
			access()
		})
	}
}

func TestSnapshotRunByIDEndedAndPendingModelRequest(t *testing.T) {
	// Zero snapshot and zero run view.
	var zero session.Snapshot
	var zeroRun session.RunView
	if rv, ok := zero.RunByID(session.RunID{}); ok || rv.ID() != (session.RunID{}) {
		t.Fatalf("zero.RunByID(zero) = (%v, %t)", rv.ID(), ok)
	}
	if req, ok := zero.PendingModelRequest(); ok || req != (session.ModelRequestID{}) {
		t.Fatalf("zero.PendingModelRequest() = (%v, %t)", req, ok)
	}
	if ev, ok := zeroRun.Ended(); ok || ev.RunID() != (session.RunID{}) {
		t.Fatalf("zeroRun.Ended() = (%v, %t)", ev.RunID(), ok)
	}

	h := newSessionHistory(t)
	s := boundSession(t, h, sessionPolicy())
	scope := testSessionID(t)
	otherScope, err := sessionid.ParseSessionID("SES2222222222222222222222")
	mustBatch(t, err)
	foreignRun := allocatedRun(t, otherScope, 1)

	// Uncreated snapshot: idle, no runs, no pending request.
	uncreated := s.Snapshot()
	if _, ok := uncreated.PendingModelRequest(); ok {
		t.Fatal("uncreated snapshot reported pending request")
	}
	if _, ok := uncreated.RunByID(foreignRun); ok {
		t.Fatal("uncreated snapshot matched foreign run")
	}

	// Start run 1 with model binding and input, before any request.
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	mustBatch(t, b.ReplaceModelBinding(scope, session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	run1 := batchRun(t, b)
	batchInput(t, b, run1, []byte("hello"))
	submitBatch(t, s, b)

	snapActiveNoReq := s.Snapshot()
	if _, ok := snapActiveNoReq.PendingModelRequest(); ok {
		t.Fatal("active run without request reported pending request")
	}
	if _, ok := snapActiveNoReq.RunByID(session.RunID{}); ok {
		t.Fatal("RunByID matched zero ID")
	}
	if _, ok := snapActiveNoReq.RunByID(foreignRun); ok {
		t.Fatal("RunByID matched foreign-session run")
	}
	if _, ok := snapActiveNoReq.RunByID(allocatedRun(t, scope, 2)); ok {
		t.Fatal("RunByID matched absent future run")
	}
	rv1Pre, ok := snapActiveNoReq.RunByID(run1)
	if !ok || rv1Pre.ID() != run1 {
		t.Fatalf("RunByID(run1) = (%v, %t)", rv1Pre.ID(), ok)
	}
	if _, ended := rv1Pre.Ended(); ended {
		t.Fatal("active run reported Ended")
	}

	// Add ModelRequest: PendingModelRequest reports (req1, true).
	b = beginBatch(t, s)
	req1, err := b.AddModelRequest(run1, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{1}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	snapPending := s.Snapshot()
	if got, ok := snapPending.PendingModelRequest(); !ok || got != req1 {
		t.Fatalf("PendingModelRequest() = (%v, %t), want (%v, true)", got, ok, req1)
	}

	// InvocationFailure clears pending.
	b = beginBatch(t, s)
	mustBatch(t, b.AddInvocationFailure(req1, session.InvocationFailure{Class: session.InvocationFailureTransport}))
	submitBatch(t, s, b)
	if got, ok := s.Snapshot().PendingModelRequest(); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("after InvocationFailure: PendingModelRequest() = (%v, %t)", got, ok)
	}

	// New request followed by non-completed RunEnded (retains internal lifecycle.pending)
	// plus trailing idle context replacement in the same commit.
	b = beginBatch(t, s)
	req2, err := b.AddModelRequest(run1, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{2}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	if got, ok := s.Snapshot().PendingModelRequest(); !ok || got != req2 {
		t.Fatalf("second PendingModelRequest() = (%v, %t), want (%v, true)", got, ok, req2)
	}
	preEndSnap := s.Snapshot()
	preEndRun, _ := preEndSnap.RunByID(run1)

	b = beginBatch(t, s)
	mustBatch(t, b.AddRunEnded(run1, session.RunEnded{Reason: session.RunEndedInterrupted, Explanation: new("stopped")}))
	mustBatch(t, b.ReplaceModelBinding(scope, session.ModelBinding{Route: "r2", APIFlavor: "a", Model: "m2"}))
	submitBatch(t, s, b)
	postEndSnap := s.Snapshot()

	// Idle after non-completed ending MUST NOT expose retained internal pending request.
	if got, ok := postEndSnap.PendingModelRequest(); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("idle after interrupted pending request: PendingModelRequest() = (%v, %t)", got, ok)
	}
	// RunView.Ended finds RunEnded in O(1) despite trailing idle context record.
	rv1Post, ok := postEndSnap.RunByID(run1)
	if !ok || rv1Post.ID() != run1 {
		t.Fatalf("postEndSnap.RunByID(run1) = (%v, %t)", rv1Post.ID(), ok)
	}
	ev1, ended := rv1Post.Ended()
	if !ended || ev1.RunID() != run1 || ev1.Reason() != session.RunEndedInterrupted || ev1.BulkToolCloseout() {
		t.Fatalf("rv1Post.Ended() = (%+v, %t)", ev1, ended)
	}
	if expl, ok := ev1.Explanation(); !ok || expl != "stopped" {
		t.Fatalf("ev1.Explanation() = (%q, %t)", expl, ok)
	}
	// Prior snapshots and RunViews remain immutable.
	if _, ended := preEndRun.Ended(); ended {
		t.Fatal("pre-ending RunView mutated after ending commit")
	}
	if preRunAgain, ok := preEndSnap.RunByID(run1); !ok {
		t.Fatal("preEndSnap lost run1")
	} else if _, ended := preRunAgain.Ended(); ended {
		t.Fatal("pre-ending Snapshot.RunByID mutated after ending commit")
	}
	if got, ok := preEndSnap.PendingModelRequest(); !ok || got != req2 {
		t.Fatalf("preEndSnap.PendingModelRequest() changed: (%v, %t)", got, ok)
	}

	// Same-commit multiple runs: start run2 + end run2 (limit) + start run3 + end run3 (completed) + start run4 (active).
	b = beginBatch(t, s)
	run2 := batchRun(t, b)
	mustBatch(t, b.AddRunEnded(run2, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true}))
	run3 := batchRun(t, b)
	mustBatch(t, b.EndRun(session.RunEndedCompleted))
	run4 := batchRun(t, b)
	submitBatch(t, s, b)
	multiSnap := s.Snapshot()

	for _, tc := range []struct {
		id     session.RunID
		ended  bool
		reason session.RunEndedReason
		bulk   bool
	}{
		{run1, true, session.RunEndedInterrupted, false},
		{run2, true, session.RunEndedLimit, true},
		{run3, true, session.RunEndedCompleted, false},
		{run4, false, "", false},
	} {
		rv, ok := multiSnap.RunByID(tc.id)
		if !ok || rv.ID() != tc.id {
			t.Fatalf("RunByID(%v) = (%v, %t)", tc.id, rv.ID(), ok)
		}
		ev, gotEnded := rv.Ended()
		if gotEnded != tc.ended {
			t.Fatalf("run %v Ended() = %t, want %t", tc.id, gotEnded, tc.ended)
		}
		if tc.ended && (ev.RunID() != tc.id || ev.Reason() != tc.reason || ev.BulkToolCloseout() != tc.bulk) {
			t.Fatalf("run %v ending mismatch: id=%v reason=%v bulk=%t", tc.id, ev.RunID(), ev.Reason(), ev.BulkToolCloseout())
		}
	}

	// run4 started after run1 ended interrupted with req2 internally pending;
	// PendingModelRequest must never surface stale pending state across runs.
	if got, ok := multiSnap.PendingModelRequest(); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("multiSnap with active run4: PendingModelRequest() = (%v, %t)", got, ok)
	}

	// Accepted ModelResponse clears PendingModelRequest.
	b = beginBatch(t, s)
	req4, err := b.AddModelRequest(run4, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{4}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	if got, ok := s.Snapshot().PendingModelRequest(); !ok || got != req4 {
		t.Fatalf("run4 pending = (%v, %t), want (%v, true)", got, ok, req4)
	}
	b = beginBatch(t, s)
	mustBatch(t, b.AddModelResponse(req4, session.ModelResponse{Terminal: session.ResponseTerminalNormal}))
	submitBatch(t, s, b)
	if got, ok := s.Snapshot().PendingModelRequest(); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("after ModelResponse: PendingModelRequest() = (%v, %t)", got, ok)
	}

	// Spare-capacity immutability: after multiple prior endings so runEndings has
	// grown and has spare capacity, capture a snapshot while run4 is still active,
	// end run4 into spare capacity, and verify the earlier snapshot stays unchanged.
	beforeRun4End := s.Snapshot()
	beforeRun4View, _ := beforeRun4End.RunByID(run4)
	b = beginBatch(t, s)
	mustBatch(t, b.EndRun(session.RunEndedCompleted))
	submitBatch(t, s, b)
	if _, ended := beforeRun4View.Ended(); ended {
		t.Fatal("earlier RunView observed ending appended into spare capacity")
	}
	if rv, ok := beforeRun4End.RunByID(run4); !ok {
		t.Fatal("earlier Snapshot lost run4")
	} else if _, ended := rv.Ended(); ended {
		t.Fatal("earlier Snapshot.RunByID observed ending appended into spare capacity")
	}
	if ev, ended := s.Snapshot().RunAt(3).Ended(); !ended || ev.RunID() != run4 || ev.Reason() != session.RunEndedCompleted {
		t.Fatalf("post-end run4 Ended() = (%+v, %t)", ev, ended)
	}
}
