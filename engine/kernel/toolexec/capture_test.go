package toolexec_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// requireCaptureFailed checks a terminal capture failure that retained no
// payload text and appended nothing beyond appends.
func requireCaptureFailed(t *testing.T, f *fixture, c *toolexec.Call, exec *executor, res toolexec.Result, err error, invoked bool, appends int32) {
	t.Helper()
	if !errors.Is(err, toolexec.ErrCaptureFailed) || res.Stage != toolexec.StageCaptureFailed || res.Invoked != invoked {
		t.Fatalf("Execute() = %+v, %v", res, err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatal("error leaks payload")
	}
	if exec.prepares != 1 || exec.executes != map[bool]int{false: 0, true: 1}[invoked] || f.backend.appends.Load() != appends {
		t.Fatalf("prepares = %d, executes = %d, appends = %d", exec.prepares, exec.executes, f.backend.appends.Load())
	}
	if _, d := toolRecords(f.loaded(t)); d != 0 {
		t.Fatal("capture failure appended a disposition")
	}
	if _, err := c.Execute(context.Background()); !errors.Is(err, toolexec.ErrCallComplete) || exec.prepares != 1 {
		t.Fatal("capture failure re-entered")
	}
}

func TestCaptureFailedPreparation(t *testing.T) {
	inv := func(mut func(*session.ToolInvocation)) *session.ToolInvocation {
		v := &session.ToolInvocation{Name: "read", Arguments: value.Map{"path": value.String("SECRET")}}
		if mut != nil {
			mut(v)
		}
		return v
	}
	disp := func(mut func(*session.ToolDisposition)) *session.ToolDisposition {
		d := notInvoked(session.ToolNotInvokedPolicyRejected)
		if mut != nil {
			mut(&d)
		}
		return &d
	}
	for name, p := range map[string]toolexec.Preparation{
		"empty":                       {},
		"both branches":               {Invocation: inv(nil), NotInvoked: disp(nil)},
		"invocation run id":           {Invocation: inv(func(v *session.ToolInvocation) { v.RunID = 1 })},
		"invocation request id":       {Invocation: inv(func(v *session.ToolInvocation) { v.RequestID = 1 })},
		"invocation call id":          {Invocation: inv(func(v *session.ToolInvocation) { v.CallID = 3 })},
		"invocation prerequisites":    {Invocation: inv(func(v *session.ToolInvocation) { v.Prerequisites = []uint64{1} })},
		"invocation empty name":       {Invocation: inv(func(v *session.ToolInvocation) { v.Name = "" })},
		"invocation non-UTF-8 name":   {Invocation: inv(func(v *session.ToolInvocation) { v.Name = "\xff" })},
		"not invoked call id":         {NotInvoked: disp(func(d *session.ToolDisposition) { d.CallID = 1 })},
		"not invoked returned branch": {NotInvoked: &session.ToolDisposition{Returned: returned(session.ToolReturnSuccess, "SECRET").Returned}},
		"not invoked extra branch": {NotInvoked: disp(func(d *session.ToolDisposition) {
			d.Indeterminate = indeterminate(session.ToolIndeterminateOther).Indeterminate
		})},
		"not invoked unknown reason": {NotInvoked: disp(func(d *session.ToolDisposition) { d.NotInvoked.Reason = "SECRET" })},
		"not invoked invalid diagnostic": {NotInvoked: disp(func(d *session.ToolDisposition) {
			d.Diagnostic = new("SECRET\xff")
		})},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			exec := preparing(p)
			c := newCall(t, f, exec, stepInput(f.calls[2]))
			res, err := c.Execute(context.Background())
			requireCaptureFailed(t, f, c, exec, res, err, false, 0)
			if i, _ := toolRecords(f.loaded(t)); i != 0 {
				t.Fatal("invocation appended")
			}
		})
	}
}

func TestCaptureFailedOutcome(t *testing.T) {
	overLimitText := returned(session.ToolReturnSuccess, bigText(200))
	// Admissible as a payload but over the commit's byte-string limit.
	json := []byte(`"` + bigText(2000) + `"`)
	overCommitJSON := toolexec.Outcome{Returned: &session.ToolReturned{Status: session.ToolReturnSuccess, Output: session.ToolOutput{
		Capture: session.ToolCaptureComplete,
		Parts:   []session.ToolOutputPart{{JSON: &json}},
	}}}
	cases := map[string]struct {
		out  toolexec.Outcome
		kind toolexec.DispositionKind
	}{
		"empty":                  {kind: toolexec.DispositionNone},
		"diagnostic only":        {out: toolexec.Outcome{Diagnostic: new("SECRET")}, kind: toolexec.DispositionNone},
		"two branches":           {out: toolexec.Outcome{Returned: returned(session.ToolReturnSuccess, "SECRET").Returned, NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedOther}}, kind: toolexec.DispositionNone},
		"synthesized run id":     {out: func() toolexec.Outcome { o := returned(session.ToolReturnSuccess, "SECRET"); o.RunID = 1; return o }(), kind: toolexec.DispositionNone},
		"synthesized call id":    {out: func() toolexec.Outcome { o := returned(session.ToolReturnSuccess, "SECRET"); o.CallID = 1; return o }(), kind: toolexec.DispositionNone},
		"unknown status":         {out: returned("SECRET", "x"), kind: toolexec.DispositionReturned},
		"complete indeterminate": {out: toolexec.Outcome{Indeterminate: &session.ToolIndeterminate{Reason: session.ToolIndeterminateOther, Output: textOutput(session.ToolCaptureComplete, "SECRET")}}, kind: toolexec.DispositionIndeterminate},
		"over payload limit":     {out: overLimitText, kind: toolexec.DispositionReturned},
		"over commit limit":      {out: overCommitJSON, kind: toolexec.DispositionReturned},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			exec := executing(tc.out)
			c := newCall(t, f, exec, stepInput(f.calls[0]))
			res, err := c.Execute(context.Background())
			requireCaptureFailed(t, f, c, exec, res, err, true, 1)
			if res.DispositionKind != tc.kind || !res.InvocationCommit.Accepted {
				t.Fatalf("Result = %+v", res)
			}
			if i, _ := toolRecords(f.loaded(t)); i != 1 {
				t.Fatal("invocation not retained")
			}
		})
	}
}
