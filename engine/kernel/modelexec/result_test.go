package modelexec_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
)

func TestStageString(t *testing.T) {
	for s, want := range map[modelexec.Stage]string{
		modelexec.StageInitial:       "initial",
		modelexec.StageRequestCommit: "request-commit",
		modelexec.StageAdmission:     "admission",
		modelexec.StageInvoke:        "invoke",
		modelexec.StageOutcomeCommit: "outcome-commit",
		modelexec.StageCaptureFailed: "capture-failed",
		modelexec.StageCompleted:     "completed",
		modelexec.Stage(99):          "Stage(99)",
	} {
		if got := s.String(); got != want {
			t.Errorf("Stage(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

func TestOutcomeKindString(t *testing.T) {
	for k, want := range map[modelexec.OutcomeKind]string{
		modelexec.OutcomeNone:     "none",
		modelexec.OutcomeResponse: "response",
		modelexec.OutcomeFailure:  "failure",
		modelexec.OutcomeKind(-1): "OutcomeKind(-1)",
	} {
		if got := k.String(); got != want {
			t.Errorf("OutcomeKind(%d).String() = %q, want %q", int(k), got, want)
		}
	}
}
