package modelexec

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// TestValidateProgressByteBounds covers bounds unreachable through limits that
// also admit request construction: per-update MaxBytes below the per-field
// string limits, and the overflow-safe CallDelta aggregate.
func TestValidateProgressByteBounds(t *testing.T) {
	wide := codec.Limits{MaxBytes: 300, MaxStringBytes: 200, MaxByteStringBytes: 200, MaxArrayElements: 4, MaxMapPairs: 4, MaxDepth: 8, MaxNodes: 64, MaxCollectionElements: 16}
	huge := codec.Limits{MaxBytes: 2000, MaxStringBytes: 2000, MaxByteStringBytes: 2000, MaxArrayElements: 4, MaxMapPairs: 4, MaxDepth: 8, MaxNodes: 64, MaxCollectionElements: 16}
	narrow := wide
	narrow.MaxBytes = 100
	call := func(id, name, args int) Progress {
		return Progress{CallDelta: &RequestedCallDelta{ProviderCallID: strings.Repeat("i", id), Name: strings.Repeat("n", name), Arguments: make([]byte, args)}}
	}
	text := func(n int) Progress {
		return Progress{ContentDelta: &ContentDelta{Kind: session.ResponseContentOutput, Text: strings.Repeat("t", n)}}
	}
	summary := func(n int) Progress {
		return Progress{Status: &InvocationStatus{Phase: InvocationStatusWaitingUpstream, Summary: strings.Repeat("s", n)}}
	}
	for _, tc := range []struct {
		name   string
		limits codec.Limits
		p      Progress
		ok     bool
	}{
		{"call at aggregate limit", wide, call(100, 100, 100), true},
		{"call name over aggregate", wide, call(200, 101, 0), false},
		{"call arguments over aggregate", wide, call(100, 100, 101), false},
		{"call id over MaxBytes", narrow, call(150, 0, 0), false},
		{"call id at MaxBytes", narrow, call(100, 0, 0), true},
		{"text at MaxBytes", narrow, text(100), true},
		{"text over MaxBytes", narrow, text(101), false},
		{"text over MaxStringBytes", wide, text(201), false},
		{"status summary at MaxBytes", narrow, summary(100), true},
		{"status summary over MaxBytes", narrow, summary(101), false},
		{"status summary at MaxStringBytes", wide, summary(200), true},
		{"status summary over MaxStringBytes", wide, summary(201), false},
		{"status summary at constant cap", huge, summary(MaxInvocationStatusSummaryBytes), true},
		{"status summary over constant cap", huge, summary(MaxInvocationStatusSummaryBytes + 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := validateAndDetachProgress(tc.p, tc.limits)
			if ok != tc.ok {
				t.Fatalf("validateAndDetachProgress() ok = %v; want %v", ok, tc.ok)
			}
			if !ok && got != (Progress{}) {
				t.Fatalf("dropped update returned %+v", got)
			}
		})
	}
}
