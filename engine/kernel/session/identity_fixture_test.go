package session_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// allocatedRun builds a real provisional prefix rather than constructing an ID.
func allocatedRun(t testing.TB, scope sessionid.SessionID, count uint64) session.RunID {
	t.Helper()
	s, err := session.New(newSessionHistory(t), scope, testConfigFor(sessionPolicy()))
	mustBatch(t, err)
	b := beginBatch(t, s)
	defer b.Discard() //nolint:errcheck // Test-only provisional prefix.
	mustBatch(t, b.Create())
	var run session.RunID
	for range count {
		if run != (session.RunID{}) {
			mustBatch(t, b.EndRun(session.RunEndedInterrupted))
		}
		run = batchRun(t, b)
	}
	return run
}

// allocationBatch recreates a bounded fixture's run prefix in the same scope.
func allocationBatch(t testing.TB, run session.RunID) (*session.Session, *session.SessionCommit) {
	t.Helper()
	mustBatch(t, run.Validate())
	s, err := session.New(newSessionHistory(t), run.SessionID(), testConfigFor(sessionPolicy()))
	mustBatch(t, err)
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	for {
		if batchRun(t, b) == run {
			return s, b
		}
		mustBatch(t, b.EndRun(session.RunEndedInterrupted))
	}
}

func allocatedInput(t testing.TB, run session.RunID, count uint64) session.UserInputID {
	t.Helper()
	_, b := allocationBatch(t, run)
	defer b.Discard() //nolint:errcheck // Test-only provisional prefix.
	var id session.UserInputID
	for range count {
		var err error
		id, err = b.AddUserInput(run, session.UserInput{})
		mustBatch(t, err)
	}
	return id
}

func allocatedRequest(t testing.TB, run session.RunID, count uint64) session.ModelRequestID {
	t.Helper()
	s, b := allocationBatch(t, run)
	mustBatch(t, b.ReplaceModelBinding(run.SessionID(), session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	submitBatch(t, s, b)
	var id session.ModelRequestID
	for range count {
		b = beginBatch(t, s)
		var err error
		id, err = b.AddModelRequest(run, captureCommit(t, b), session.ModelRequest{Recipe: session.ConstructionRecipe{Algorithm: "fixture", Version: 1, Check: []byte{1}}})
		mustBatch(t, err)
		submitBatch(t, s, b)
		b = beginBatch(t, s)
		mustBatch(t, b.AddModelResponse(id, session.ModelResponse{Terminal: session.ResponseTerminalNormal}))
		submitBatch(t, s, b)
	}
	return id
}
