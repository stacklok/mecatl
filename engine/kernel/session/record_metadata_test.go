package session

import (
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/history"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

func internalTestHistory(t testing.TB, limits codec.Limits) *history.History {
	t.Helper()
	h, err := history.New(mem.NewUnfenced(), history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
func internalFixture(t testing.TB) (*Session, codec.Limits) {
	t.Helper()
	id, err := sessionid.ParseSessionID("SES1111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	limits := codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 8, MaxNodes: 512, MaxCollectionElements: 128}
	config := testConfigFor(Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 32768, SoftMaxPayloadBytes: 1 << 24, SoftMaxDecodedWork: 1 << 32, MaxRetainedRecords: 32768, MaxPayloadBytes: 1 << 24, MaxDecodedWork: 1 << 32})
	s, err := New(internalTestHistory(t, limits), id, config)
	if err != nil {
		t.Fatal(err)
	}
	return s, limits
}
func internalApply(t testing.TB, s *Session, records ...*materializedRecord) prepared {
	t.Helper()
	p, err := s.prepare(records, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.apply(history.Commit{Ref: p.ref, Commit: p.commit}); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestRecordMaterializationAgreementAndOwnership(t *testing.T) {
	s, limits := internalFixture(t)
	id := s.Snapshot().SessionID()
	run := RunStarted{ID: 24}
	runID := RunID{sessionID: id, ordinal: run.ID}
	input := identifiedInput{ID: UserInputID{runID: runID, ordinal: 24}, UserInput: UserInput{Parts: internalByteParts([]byte{0xff, 0, 'x'})}}
	wantInput := input.Clone()
	wantInput.RunID, wantInput.ID = run.ID, input.ID.ordinal
	constructors := []struct {
		name string
		make func() (*materializedRecord, error)
	}{
		{"created", func() (*materializedRecord, error) { return newCreatedRecord(Created{}, limits) }},
		{"input", func() (*materializedRecord, error) { return makeInputRecord(input, limits) }},
		{"start", func() (*materializedRecord, error) { return newRunStartedRecord(run, limits) }},
		{"interruption", func() (*materializedRecord, error) {
			return newRunEndedRecord(RunEnded{Reason: RunEndedInterrupted}, runID, limits)
		}},
	}
	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			r, err := tc.make()
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "input":
				if !r.input.Equal(wantInput) {
					t.Fatal("input materialization")
				}
			case "start":
				if r.started.ID != run.ID {
					t.Fatal("start materialization")
				}
			case "interruption":
				if r.ended.RunID != run.ID || r.ended.Reason != RunEndedInterrupted {
					t.Fatal("interruption materialization")
				}
			}
			dto := r.format()
			decoded, err := decodeMaterialized(dto, limits)
			if err != nil || !reflect.DeepEqual(decoded, r) {
				t.Fatalf("materialization differs: %v", err)
			}
			want := dto.Clone()
			content := input.Clone()
			clear(input.Parts[0].Media.InlineData)
			clear(dto.Payload)
			if !r.format().Equal(want) || !decoded.format().Equal(want) {
				t.Fatal("caller mutation changed bytes")
			}
			input.UserInput = content
			if err := r.checkPayload(limits); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestRequestAndEndingMaterializationOwnsCompleteValues(t *testing.T) {
	s, limits := internalFixture(t)
	run := RunID{sessionID: s.Snapshot().SessionID(), ordinal: 1}
	id := requestID(run.sessionID, run.ordinal, 2)
	retry := requestID(run.sessionID, run.ordinal, 1)
	request := identifiedRequest{ID: id, ModelRequest: ModelRequest{Source: &SourceHead{Sequence: 1, CID: contentid.Sum([]byte("source"))}, Recipe: ConstructionRecipe{Algorithm: "retained", Version: 1, Parameters: []byte{0xff}, Check: []byte{1}}, RetryOf: new(retry.RunRelative())}}
	ending := RunEnded{Reason: RunEndedCaptureFailed, Explanation: new("retained detail"), Capture: &CaptureFailureEvidence{RequestID: id.RunRelative(), Evidence: &ObservedEvidence{Correlation: new("retained correlation")}}}
	report := sessionformat.Usage{ID: 1, Report: UsageReport{State: UsageReportActive, Buckets: []UsageBucket{{Counters: UsageCounters{Input: new(int64(0))}, SelectedModel: new("model")}, {SelectedRoute: new("route")}}}}
	wantUsage := report.Clone()
	u := interactionRecord(t)(newUsageRecord(report, limits))
	wantRequest, wantEnding := request.Clone(), ending.Clone()
	wantRequest.RunID, wantRequest.ID = run.ordinal, id.requestOrdinal
	wantEnding.RunID = run.ordinal
	r := interactionRecord(t)(makeRequestRecord(request, limits))
	e := interactionRecord(t)(newRunEndedRecord(ending, run, limits))
	request.Recipe.Parameters[0] = 0
	request.Recipe.Check[0] = 0
	*request.RetryOf = id.RunRelative()
	*ending.Explanation = "changed"
	*ending.Capture.Evidence.Correlation = "changed"
	*report.Report.Buckets[0].Counters.Input = 99
	*report.Report.Buckets[0].SelectedModel = "changed"
	report.Report.Buckets[1] = UsageBucket{}
	if !u.usage.Equal(wantUsage) {
		t.Fatal("usage materialization borrowed caller storage")
	}
	if !r.request.Equal(wantRequest) || !e.ended.Equal(wantEnding) {
		t.Fatal("proposal backing lost full values or retained caller storage")
	}
	for _, original := range []*materializedRecord{r, e, u} {
		dto := original.format()
		decoded, err := decodeMaterialized(dto, limits)
		if err != nil {
			t.Fatal(err)
		}
		clear(dto.Payload)
		if original == decoded || !reflect.DeepEqual(original, decoded) {
			t.Fatal("decoded backing must be detached and equivalent")
		}
	}
	if ((*materializedRecord)(nil)).minimalEnding() || r.minimalEnding() || e.minimalEnding() {
		t.Fatal("zero, wrong kind or detailed ending classified as minimal")
	}
}

func TestMaterializedPreflightBoundedDecodeDoesNotPublish(t *testing.T) {
	s, limits := internalFixture(t)
	id := s.Snapshot().SessionID()
	run := RunID{sessionID: id, ordinal: 1}
	created, err := newCreatedRecord(Created{}, limits)
	if err != nil {
		t.Fatal(err)
	}
	start, err := newRunStartedRecord(RunStarted{ID: run.SessionRelative()}, limits)
	if err != nil {
		t.Fatal(err)
	}
	first, err := makeInputRecord(identifiedInput{ID: UserInputID{runID: run, ordinal: 1}, UserInput: UserInput{Parts: internalByteParts(make([]byte, 512))}}, limits)
	if err != nil {
		t.Fatal(err)
	}
	p := internalApply(t, s, created, start, first)
	second, err := makeInputRecord(identifiedInput{ID: UserInputID{runID: run, ordinal: 2}, UserInput: UserInput{Parts: internalByteParts(make([]byte, 512))}}, limits)
	if err != nil {
		t.Fatal(err)
	}
	closeout, err := newRunEndedRecord(RunEnded{Reason: RunEndedInterrupted}, run, limits)
	if err != nil {
		t.Fatal(err)
	}
	// Ending idle isolates record accounting from the real closeout reservation,
	// which intentionally encodes its own small proposal.
	records := []*materializedRecord{second, closeout}
	before := s.Snapshot()
	if err := s.preflight(records, p.ref, uint64(len(second.value.Payload)+len(closeout.value.Payload))); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, s.Snapshot()) || !internalUserInputsMatch(s.Snapshot(), run, 1) {
		t.Fatal("preflight published")
	}
}
