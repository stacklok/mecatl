package runtimetest

import (
	"testing"

	"github.com/stacklok/mecatl/kernel/codec"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
)

// MustSnapshot returns rt's Snapshot, failing t on error.
func MustSnapshot(t testing.TB, rt *sessionruntime.SessionRuntime) session.Snapshot {
	t.Helper()
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return snap
}

// RequestAndFailureCounts returns how many ModelRequest and InvocationFailure
// records snap holds.
func RequestAndFailureCounts(snap session.Snapshot) (requests, failures int) {
	for i := range snap.RecordCount() {
		rv := snap.RecordAt(i)
		if _, ok := rv.ModelRequest(); ok {
			requests++
		}
		if _, ok := rv.InvocationFailure(); ok {
			failures++
		}
	}
	return requests, failures
}

// RecipeParameters decodes, in record order, the ParametersV1 recorded in each
// ModelRequest of snap under limits, failing t on a decode error.
func RecipeParameters(t testing.TB, snap session.Snapshot, limits codec.Limits) []modelrequestformat.ParametersV1 {
	t.Helper()
	var out []modelrequestformat.ParametersV1
	for i := range snap.RecordCount() {
		mr, ok := snap.RecordAt(i).ModelRequest()
		if !ok {
			continue
		}
		p, err := codec.Decode[modelrequestformat.ParametersV1](mr.Recipe().Parameters().Copy(), limits)
		if err != nil {
			t.Fatalf("decode recipe parameters %d: %v", i, err)
		}
		out = append(out, p)
	}
	return out
}
