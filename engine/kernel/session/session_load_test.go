package session_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Faults stay at the real History byte boundary; afterHead appends after the pin.
type loadBackend struct {
	history.Backend
	reads                   []history.ByteReadRequest
	observes, appends       int
	afterHead               func()
	prefix                  *history.CommitRef
	corrupt                 bool
	observeError, readError error
}

func (b *loadBackend) Append(context.Context, resourceid.ID, history.CommitRef, history.ByteCommit) (history.Observation, error) {
	b.appends++
	return history.Observation{}, errors.New("load backend append")
}
func (b *loadBackend) Observe(ctx context.Context, id resourceid.ID, sequence int64) (history.Observation, error) {
	b.observes++
	if b.observeError != nil {
		return history.Observation{}, b.observeError
	}
	o, err := b.Backend.Observe(ctx, id, sequence)
	if err == nil && b.afterHead != nil {
		f := b.afterHead
		b.afterHead = nil
		f()
	}
	return o, err
}
func (b *loadBackend) Read(ctx context.Context, id resourceid.ID, r history.ByteReadRequest) ([]history.ByteCommit, error) {
	b.reads = append(b.reads, r)
	if b.readError != nil {
		return nil, b.readError
	}
	if b.prefix != nil {
		r.Through = *b.prefix
	}
	commits, err := b.Backend.Read(ctx, id, r)
	if err == nil && b.corrupt && len(commits) != 0 {
		commits[0].Bytes[0] ^= 1
	}
	return commits, err
}

func TestLoadLifecycleAndOwnership(t *testing.T) {
	backend := mem.NewUnfenced()
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	input := batchInput(t, b, run, []byte{0xff, 0, 'x'})
	submitBatch(t, s, b)
	for _, stage := range []string{"active", "idle", "successor"} {
		t.Run(stage, func(t *testing.T) {
			want := s.Snapshot()
			reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
			loaded, err := session.Load(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), testConfigFor(sessionPolicy()))
			mustBatch(t, err)
			if loaded == s || !reflect.DeepEqual(loaded.Snapshot(), want) {
				t.Fatal("fresh load differs")
			}
			if reader.observes != 1 || len(reader.reads) != int(want.Head().Sequence) {
				t.Fatal("pin/page count")
			}
			for i, r := range reader.reads {
				if r.Through != want.Head() || r.After.Sequence != int64(i) || r.MaxCommits != 1 || r.MaxBytes != sessionPolicy().CommitLimits.MaxBytes {
					t.Fatalf("page: %+v", r)
				}
			}
			v := loaded.Snapshot()
			clear(inputBytes(lookupInput(t, v, input.RunID(), 1)))
			raw := v.RecordAt(2).MutableClone()
			clear(raw.Payload)
			if !reflect.DeepEqual(loaded.Snapshot(), want) || !reflect.DeepEqual(s.Snapshot(), want) {
				t.Fatal("loaded storage aliases exports")
			}
			assertHistoryHead(t, h, want.Head())
		})
		loaded, err := session.Load(context.Background(), h, testSessionID(t), testConfigFor(sessionPolicy()))
		mustBatch(t, err)
		s = loaded
		if stage == "successor" {
			break
		}
		next := beginBatch(t, s)
		if stage == "active" {
			mustBatch(t, next.EndRun(session.RunEndedInterrupted))
		} else {
			nextRun := batchRun(t, next)
			second := batchInput(t, next, nextRun, []byte("second"))
			if second != allocatedInput(t, nextRun, 1) || nextRun != allocatedRun(t, testSessionID(t), 2) {
				t.Fatal("reload numbering")
			}
		}
		submitBatch(t, s, next)
	}
	// Loading restores owner legality, not just visible facts.
	b = beginBatch(t, s)
	if _, err := b.AddUserInput(input.RunID(), session.UserInput{}); !errors.Is(err, session.ErrTransition) {
		t.Fatal("reload forgot closed owner")
	}
	mustBatch(t, b.Discard())
}

func TestLoadPinsBeforeLaterAppend(t *testing.T) {
	backend := mem.NewUnfenced()
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	submitBatch(t, s, b)
	b = beginBatch(t, s)
	batchInput(t, b, run, []byte("first"))
	submitBatch(t, s, b)
	pinned := s.Snapshot()
	reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}, afterHead: func() { b := beginBatch(t, s); batchInput(t, b, run, []byte("later")); submitBatch(t, s, b) }}
	loaded, err := session.Load(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), testConfigFor(sessionPolicy()))
	mustBatch(t, err)
	if !reflect.DeepEqual(loaded.Snapshot(), pinned) || s.Snapshot().Head() == pinned.Head() || reader.observes != 1 || len(reader.reads) != 2 {
		t.Fatal("load exceeded pin")
	}
	for _, r := range reader.reads {
		if r.Through != pinned.Head() {
			t.Fatal("endpoint drift")
		}
	}
	assertHistoryHead(t, h, s.Snapshot().Head())
}

func TestLoadAfterAcceptedBeforeLocalApply(t *testing.T) {
	lostAck := errors.New("acknowledgment lost")
	backend := &batchBackend{Backend: mem.NewUnfenced(), fail: lostAck, accept: true}
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	input := batchInput(t, b, run, []byte("accepted"))
	before := s.Snapshot()
	if res, err := s.SubmitCommit(context.Background(), b); res.Proposal != backend.attempts[0].commit.Ref || res.Accepted || res.Head != (history.CommitRef{}) || res.ReloadRequired || !errors.Is(err, lostAck) {
		t.Fatalf("uncertain: %+v, %v", res, err)
	}
	if !reflect.DeepEqual(s.Snapshot(), before) || len(backend.attempts) != 1 {
		t.Fatal("hidden retry/publication")
	}
	// Abandon the unresolved batch. Fresh recovery neither retries nor repairs it.
	readOnly := newLifecycleHistory(t, readOnlyHistoryBackend{Backend: backend, t: t})
	loaded, err := session.Load(context.Background(), readOnly, testSessionID(t), testConfigFor(sessionPolicy()))
	mustBatch(t, err)
	v := loaded.Snapshot()
	if v.Head() != backend.attempts[0].commit.Ref || !v.Created() || v.ActiveRun() != run || v.RunCount() != 1 || !userInputsMatch(v, run, 1) || lookupInput(t, v, input.RunID(), 1).ID() != input || string(inputBytes(lookupInput(t, v, input.RunID(), 1))) != "accepted" || !reflect.DeepEqual(s.Snapshot(), before) || len(backend.attempts) != 1 {
		t.Fatal("crash recovery lost facts or changed abandoned object")
	}
	if _, err := s.BeginCommit(); !errors.Is(err, session.ErrBatch) {
		t.Fatal("reload released old slot")
	}
	assertHistoryHead(t, h, v.Head())
}

func TestLoadRedactsBackendFailures(t *testing.T) {
	backend := mem.NewUnfenced()
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	submitBatch(t, s, b)
	for _, stage := range []string{"observation", "read"} {
		t.Run(stage, func(t *testing.T) {
			marker := errors.New("backend marker must remain private")
			reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
			if stage == "observation" {
				reader.observeError = marker
			} else {
				reader.readError = marker
			}
			loaded, err := session.Load(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), testConfigFor(sessionPolicy()))
			if loaded != nil || !errors.Is(err, marker) || strings.Contains(err.Error(), marker.Error()) || reader.appends != 0 {
				t.Fatalf("redacted failure: %v, %v", loaded, err)
			}
		})
	}
	reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
	loaded, err := session.Load(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), testConfigFor(sessionPolicy()))
	if err != nil || loaded == nil || !loaded.Snapshot().Created() || reader.appends != 0 {
		t.Fatalf("happy load: %v, %v", loaded, err)
	}
}

func TestLoadRejectsInvalidHistories(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		want       error
	}{
		{"unknown", "missing", history.ErrNotFound}, {"corrupt canonical bytes", "corrupt", history.ErrCorrupt},
		{"unsupported kind", "kind", session.ErrUnsupportedRecord}, {"unsupported version", "version", session.ErrUnsupportedRecord},
		{"malformed payload", "payload", codec.ErrInvalidData}, {"illegal lifecycle", "transition", session.ErrTransition},
		{"over retained policy", "retained", codec.ErrLimitExceeded}, {"over payload policy", "payload-limit", codec.ErrLimitExceeded},
		{"over commit policy", "commit-limit", codec.ErrLimitExceeded}, {"read failure", "read-error", context.Canceled},
		{"premature valid prefix", "prefix", history.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := mem.NewUnfenced()
			h := newLifecycleHistory(t, backend)
			policy := sessionPolicy()
			reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
			if tc.kind != "missing" {
				root := format.Commit{FormatVersion: 1, Timestamp: 0, InstanceID: 1, Sequence: 1, HistoryID: new(testSessionID(t).ResourceID()), Records: []format.Record{createdRecord(t).MutableClone()}}
				r, err := h.Append(context.Background(), testSessionID(t).ResourceID(), root)
				mustBatch(t, err)
				if r.Status != history.StatusAccepted {
					t.Fatal("root")
				}
				rootRef := r.Proposal
				record := startRecord(t, 1).MutableClone()
				switch tc.kind {
				case "corrupt":
					reader.corrupt = true
				case "kind":
					record.Kind = "session.future"
				case "version":
					record.KindVersion++
				case "payload":
					record.Payload = []byte{0xff}
				case "transition":
					record = createdRecord(t).MutableClone()
				case "retained":
					policy.MaxRetainedRecords = 1
					policy.SoftMaxRetainedRecords = 1
				case "payload-limit":
					policy.MaxPayloadBytes = 1
					policy.SoftMaxPayloadBytes = 1
				case "commit-limit":
					policy.MaxRecordsPerCommit = 1
				case "read-error":
					reader.readError = context.Canceled
				case "prefix":
					reader.prefix = &rootRef
				}
				records := []format.Record{record}
				if tc.kind == "commit-limit" {
					records = append(records, inputRecord(t, 1).MutableClone())
				}
				r, err = h.Append(context.Background(), testSessionID(t).ResourceID(), format.Commit{FormatVersion: 1, Timestamp: 0, InstanceID: 1, Sequence: 2, Parent: new(rootRef.CID), Records: records})
				mustBatch(t, err)
				if r.Status != history.StatusAccepted {
					t.Fatal("successor")
				}
			}
			loaded, err := session.Load(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), testConfigFor(policy))
			if loaded != nil || !errors.Is(err, tc.want) {
				t.Fatalf("Load = %v, %v; want %v", loaded, err, tc.want)
			}
		})
	}
}

func TestLoadRejectsInvalidArgumentsBeforeIO(t *testing.T) {
	reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: mem.NewUnfenced(), t: t}}
	h := newLifecycleHistory(t, reader)
	for _, tc := range []struct {
		h      *history.History
		id     session.SessionID
		policy session.Policy
		want   error
	}{
		{nil, testSessionID(t), sessionPolicy(), session.ErrIdentity}, {h, session.SessionID{}, sessionPolicy(), session.ErrIdentity}, {h, testSessionID(t), session.Policy{}, session.ErrInvalidPolicy},
	} {
		loaded, err := session.Load(context.Background(), tc.h, tc.id, testConfigFor(tc.policy))
		if loaded != nil || !errors.Is(err, tc.want) {
			t.Fatalf("invalid Load = %v, %v", loaded, err)
		}
	}
	if reader.observes != 0 || len(reader.reads) != 0 {
		t.Fatal("invalid construction did I/O")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	loaded, err := session.Load(ctx, h, testSessionID(t), testConfigFor(sessionPolicy()))
	if loaded != nil || !errors.Is(err, context.Canceled) || reader.observes != 0 {
		t.Fatalf("canceled Load: %v, %v", loaded, err)
	}
}

func TestLoadSnapshotParityAndWriterFree(t *testing.T) {
	backend := mem.NewUnfenced()
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	scope := testSessionID(t)

	checkParity := func(t *testing.T, label string, wantPending session.ModelRequestID) {
		t.Helper()
		want := s.Snapshot()
		reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
		got, err := session.LoadSnapshot(context.Background(), newLifecycleHistory(t, reader), scope, sessionPolicy())
		mustBatch(t, err)
		loaded, err := session.Load(context.Background(), newLifecycleHistory(t, readOnlyHistoryBackend{Backend: backend, t: t}), scope, testConfigFor(sessionPolicy()))
		mustBatch(t, err)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(got, loaded.Snapshot()) {
			t.Fatalf("%s: LoadSnapshot differs from live/Load snapshot", label)
		}
		if reader.appends != 0 || reader.observes != 1 || len(reader.reads) != int(want.Head().Sequence) {
			t.Fatalf("%s: unexpected I/O counts: appends=%d observes=%d reads=%d", label, reader.appends, reader.observes, len(reader.reads))
		}
		pending, hasPending := got.PendingModelRequest()
		if hasPending != (wantPending != (session.ModelRequestID{})) || pending != wantPending {
			t.Fatalf("%s: PendingModelRequest() = (%v, %t), want (%v, %t)", label, pending, hasPending, wantPending, wantPending != (session.ModelRequestID{}))
		}
		assertHistoryHead(t, h, want.Head())
	}

	// Stage 1: active run with pending model request.
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	mustBatch(t, b.ReplaceModelBinding(scope, session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	run1 := batchRun(t, b)
	batchInput(t, b, run1, []byte{0xff, 0, 'x'})
	req1, err := b.AddModelRequest(run1, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{1}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	checkParity(t, "active-pending", req1)

	// Stage 2: non-completed ending retaining internal pending request.
	b = beginBatch(t, s)
	mustBatch(t, b.EndRun(session.RunEndedInterrupted))
	submitBatch(t, s, b)
	checkParity(t, "interrupted-with-pending", session.ModelRequestID{})

	// Stage 3: completed run with response and clean ending.
	b = beginBatch(t, s)
	run2 := batchRun(t, b)
	batchInput(t, b, run2, []byte("second"))
	req2, err := b.AddModelRequest(run2, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{2}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	b = beginBatch(t, s)
	mustBatch(t, b.AddModelResponse(req2, session.ModelResponse{Terminal: session.ResponseTerminalNormal}))
	mustBatch(t, b.EndRun(session.RunEndedCompleted))
	submitBatch(t, s, b)
	checkParity(t, "completed", session.ModelRequestID{})

	// Stage 4: bulk tool closeout with limit ending.
	b = beginBatch(t, s)
	run3 := batchRun(t, b)
	req3, err := b.AddModelRequest(run3, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{3}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	b = beginBatch(t, s)
	mustBatch(t, b.AddModelResponse(req3, session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Call: &session.RequestedCall{Name: "tool", Arguments: []byte("{}")}}},
	}))
	mustBatch(t, b.AddRunEnded(run3, session.RunEnded{Reason: session.RunEndedLimit, BulkToolCloseout: true}))
	submitBatch(t, s, b)
	checkParity(t, "bulk-limit", session.ModelRequestID{})

	// Stage 5: capture-failed ending with pending request + same-commit multi-run start/end.
	b = beginBatch(t, s)
	run4 := batchRun(t, b)
	req4, err := b.AddModelRequest(run4, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "a", Version: 1, Check: []byte{4}}})
	mustBatch(t, err)
	submitBatch(t, s, b)
	b = beginBatch(t, s)
	mustBatch(t, b.AddRunEnded(run4, session.RunEnded{
		Reason:           session.RunEndedCaptureFailed,
		BulkToolCloseout: true,
		Capture:          &session.CaptureFailureEvidence{RequestID: req4.RunRelative(), Evidence: &session.ObservedEvidence{Detail: new("capture failed")}},
	}))
	run5 := batchRun(t, b)
	mustBatch(t, b.EndRun(session.RunEndedCompleted))
	batchRun(t, b) // run6 left active
	submitBatch(t, s, b)
	checkParity(t, "capture-failed-and-multi-run-commit", session.ModelRequestID{})

	// Replay enforces hard bounds, not soft write admission: tighten soft limits
	// below retained counts while keeping hard limits above them.
	hardOnly := sessionPolicy()
	hardOnly.SoftMaxRetainedRecords = 1
	hardOnly.SoftMaxPayloadBytes = 1
	gotHardOnly, err := session.LoadSnapshot(context.Background(), newLifecycleHistory(t, readOnlyHistoryBackend{Backend: backend, t: t}), scope, hardOnly)
	mustBatch(t, err)
	if !reflect.DeepEqual(gotHardOnly, s.Snapshot()) {
		t.Fatal("LoadSnapshot under tight soft limits differs from live snapshot")
	}
	if rv5, ok := gotHardOnly.RunByID(run5); !ok {
		t.Fatal("LoadSnapshot missing run5")
	} else if ev, ended := rv5.Ended(); !ended || ev.Reason() != session.RunEndedCompleted {
		t.Fatalf("run5 Ended() = (%+v, %t)", ev, ended)
	}

	// Exported mutable clones from LoadSnapshot must not alias retained storage.
	got, err := session.LoadSnapshot(context.Background(), newLifecycleHistory(t, readOnlyHistoryBackend{Backend: backend, t: t}), scope, sessionPolicy())
	mustBatch(t, err)
	raw := got.RecordAt(0).MutableClone()
	clear(raw.Payload)
	if !reflect.DeepEqual(got, s.Snapshot()) {
		t.Fatal("LoadSnapshot storage aliases exported clone")
	}
}

func TestLoadSnapshotPinsBeforeLaterAppend(t *testing.T) {
	backend := mem.NewUnfenced()
	h := newLifecycleHistory(t, backend)
	s := boundSession(t, h, sessionPolicy())
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	submitBatch(t, s, b)
	b = beginBatch(t, s)
	batchInput(t, b, run, []byte("first"))
	submitBatch(t, s, b)
	pinned := s.Snapshot()

	reader := &loadBackend{
		Backend: readOnlyHistoryBackend{Backend: backend, t: t},
		afterHead: func() {
			b := beginBatch(t, s)
			batchInput(t, b, run, []byte("later"))
			submitBatch(t, s, b)
		},
	}
	got, err := session.LoadSnapshot(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), sessionPolicy())
	mustBatch(t, err)
	if !reflect.DeepEqual(got, pinned) || s.Snapshot().Head() == pinned.Head() || reader.appends != 0 || reader.observes != 1 || len(reader.reads) != 2 {
		t.Fatalf("LoadSnapshot exceeded pin: head=%v pinned=%v appends=%d observes=%d reads=%d", got.Head(), pinned.Head(), reader.appends, reader.observes, len(reader.reads))
	}
	assertHistoryHead(t, h, s.Snapshot().Head())
}

func TestLoadSnapshotRejectsInvalidInputsAndHistories(t *testing.T) {
	t.Run("invalid arguments before I/O", func(t *testing.T) {
		reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: mem.NewUnfenced(), t: t}}
		h := newLifecycleHistory(t, reader)
		for _, tc := range []struct {
			name   string
			h      *history.History
			id     session.SessionID
			policy session.Policy
			want   error
		}{
			{"invalid policy", h, testSessionID(t), session.Policy{}, session.ErrInvalidPolicy},
			{"nil history", nil, testSessionID(t), sessionPolicy(), session.ErrIdentity},
			{"zero session ID", h, session.SessionID{}, sessionPolicy(), session.ErrIdentity},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := session.LoadSnapshot(context.Background(), tc.h, tc.id, tc.policy)
				if !reflect.DeepEqual(got, session.Snapshot{}) || !errors.Is(err, tc.want) {
					t.Fatalf("LoadSnapshot = (%+v, %v), want (zero, %v)", got, err, tc.want)
				}
			})
		}
		if reader.observes != 0 || len(reader.reads) != 0 || reader.appends != 0 {
			t.Fatal("invalid LoadSnapshot performed I/O")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := session.LoadSnapshot(ctx, h, testSessionID(t), sessionPolicy())
		if !reflect.DeepEqual(got, session.Snapshot{}) || !errors.Is(err, context.Canceled) || reader.observes != 0 {
			t.Fatalf("canceled LoadSnapshot = (%+v, %v)", got, err)
		}
	})

	t.Run("unknown and corrupt histories return zero snapshot", func(t *testing.T) {
		for _, tc := range []struct {
			name, kind string
			want       error
		}{
			{"unknown", "missing", history.ErrNotFound},
			{"corrupt canonical bytes", "corrupt", history.ErrCorrupt},
			{"malformed payload", "payload", codec.ErrInvalidData},
			{"illegal lifecycle", "transition", session.ErrTransition},
			{"over retained policy", "retained", codec.ErrLimitExceeded},
			{"redacted read error", "read-error", errors.New("backend secret marker")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				backend := mem.NewUnfenced()
				h := newLifecycleHistory(t, backend)
				policy := sessionPolicy()
				reader := &loadBackend{Backend: readOnlyHistoryBackend{Backend: backend, t: t}}
				if tc.kind != "missing" {
					root := format.Commit{FormatVersion: 1, Timestamp: 0, InstanceID: 1, Sequence: 1, HistoryID: new(testSessionID(t).ResourceID()), Records: []format.Record{createdRecord(t).MutableClone()}}
					r, err := h.Append(context.Background(), testSessionID(t).ResourceID(), root)
					mustBatch(t, err)
					record := startRecord(t, 1).MutableClone()
					switch tc.kind {
					case "corrupt":
						reader.corrupt = true
					case "payload":
						record.Payload = []byte{0xff}
					case "transition":
						record = createdRecord(t).MutableClone()
					case "retained":
						policy.MaxRetainedRecords = 1
						policy.SoftMaxRetainedRecords = 1
					case "read-error":
						reader.readError = tc.want
					}
					_, err = h.Append(context.Background(), testSessionID(t).ResourceID(), format.Commit{FormatVersion: 1, Timestamp: 0, InstanceID: 1, Sequence: 2, Parent: new(r.Proposal.CID), Records: []format.Record{record}})
					mustBatch(t, err)
				}
				got, err := session.LoadSnapshot(context.Background(), newLifecycleHistory(t, reader), testSessionID(t), policy)
				if !reflect.DeepEqual(got, session.Snapshot{}) || !errors.Is(err, tc.want) || reader.appends != 0 {
					t.Fatalf("LoadSnapshot = (%+v, %v), want (zero, %v)", got, err, tc.want)
				}
				if tc.kind == "read-error" && strings.Contains(err.Error(), tc.want.Error()) {
					t.Fatalf("LoadSnapshot leaked backend error text: %v", err)
				}
			})
		}
	})
}
