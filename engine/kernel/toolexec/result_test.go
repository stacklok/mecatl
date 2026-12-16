package toolexec_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

func TestStageString(t *testing.T) {
	for s, want := range map[toolexec.Stage]string{
		toolexec.StageInitial:           "initial",
		toolexec.StagePrepare:           "prepare",
		toolexec.StageInvocationCommit:  "invocation-commit",
		toolexec.StageAdmission:         "admission",
		toolexec.StageInvoke:            "invoke",
		toolexec.StageDispositionCommit: "disposition-commit",
		toolexec.StageCaptureFailed:     "capture-failed",
		toolexec.StageCompleted:         "completed",
		toolexec.Stage(99):              "Stage(99)",
	} {
		if got := s.String(); got != want {
			t.Errorf("Stage(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

func TestDispositionKindString(t *testing.T) {
	for k, want := range map[toolexec.DispositionKind]string{
		toolexec.DispositionNone:          "none",
		toolexec.DispositionReturned:      "returned",
		toolexec.DispositionNotInvoked:    "not-invoked",
		toolexec.DispositionIndeterminate: "indeterminate",
		toolexec.DispositionKind(-1):      "DispositionKind(-1)",
	} {
		if got := k.String(); got != want {
			t.Errorf("DispositionKind(%d).String() = %q, want %q", int(k), got, want)
		}
	}
}
