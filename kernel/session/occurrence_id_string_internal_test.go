package session

import (
	"math"
	"strconv"
	"testing"
)

func TestOccurrenceIDString(t *testing.T) {
	sid := testSessionID(t)
	prefix := sid.String()
	for _, n := range []uint64{1, 7, 42, 1234567890, math.MaxUint64} {
		d := strconv.FormatUint(n, 10)
		run := RunID{sessionID: sid, ordinal: n}
		request := ModelRequestID{runID: run, requestOrdinal: n}
		for name, tc := range map[string]struct{ got, want string }{
			"run":     {run.String(), prefix + ":run:" + d},
			"request": {request.String(), prefix + ":run:" + d + ":req:" + d},
			"call":    {RequestedCallID{requestID: request, ordinal: n}.String(), prefix + ":run:" + d + ":req:" + d + ":call:" + d},
			"input":   {UserInputID{runID: run, ordinal: n}.String(), prefix + ":run:" + d + ":input:" + d},
			"usage":   {UsageID{sessionID: sid, usageOrdinal: n}.String(), prefix + ":usage:" + d},
		} {
			if tc.got != tc.want {
				t.Errorf("%s(%d) = %q; want %q", name, n, tc.got, tc.want)
			}
		}
	}

	// Distinct components keep their positions.
	run := RunID{sessionID: sid, ordinal: 3}
	request := ModelRequestID{runID: run, requestOrdinal: 5}
	if got, want := (RequestedCallID{requestID: request, ordinal: 9}).String(), prefix+":run:3:req:5:call:9"; got != want {
		t.Errorf("call = %q; want %q", got, want)
	}

	// Public constructors yield the same text as direct construction.
	ctor, err := NewRunID(sid, 2)
	if err != nil || ctor.String() != prefix+":run:2" {
		t.Errorf("constructed run = %q, %v", ctor.String(), err)
	}
}

func TestOccurrenceIDStringInvalidIsEmpty(t *testing.T) {
	sid := testSessionID(t)
	run := RunID{sessionID: sid, ordinal: 1}
	request := ModelRequestID{runID: run, requestOrdinal: 1}
	for name, got := range map[string]string{
		"zero run":               RunID{}.String(),
		"run zero ordinal":       RunID{sessionID: sid}.String(),
		"run zero session":       RunID{ordinal: 1}.String(),
		"zero input":             UserInputID{}.String(),
		"input zero ordinal":     UserInputID{runID: run}.String(),
		"input zero run":         UserInputID{ordinal: 1}.String(),
		"input invalid run":      UserInputID{runID: RunID{sessionID: sid}, ordinal: 1}.String(),
		"input zero run session": UserInputID{runID: RunID{ordinal: 1}, ordinal: 1}.String(),
		"zero request":           ModelRequestID{}.String(),
		"request zero ordinal":   ModelRequestID{runID: run}.String(),
		"request zero run":       ModelRequestID{requestOrdinal: 1}.String(),
		"request invalid run":    ModelRequestID{runID: RunID{sessionID: sid}, requestOrdinal: 1}.String(),
		"zero call":              RequestedCallID{}.String(),
		"call zero ordinal":      RequestedCallID{requestID: request}.String(),
		"call zero request":      RequestedCallID{ordinal: 1}.String(),
		"call invalid request":   RequestedCallID{requestID: ModelRequestID{runID: run}, ordinal: 1}.String(),
		"call invalid inner run": RequestedCallID{requestID: ModelRequestID{runID: RunID{sessionID: sid}, requestOrdinal: 1}, ordinal: 1}.String(),
		"zero usage":             UsageID{}.String(),
		"usage zero ordinal":     UsageID{sessionID: sid}.String(),
		"usage zero session":     UsageID{usageOrdinal: 1}.String(),
	} {
		if got != "" {
			t.Errorf("%s = %q; want empty", name, got)
		}
	}
}
