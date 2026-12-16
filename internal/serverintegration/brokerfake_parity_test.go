package serverintegration

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	adapterbroker "github.com/stacklok/mecatl/internal/adapter/mcpbroker"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest/brokerfake"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// The server's broker tests run on brokerfake, not on the real broker runtime
// (#3195). TestBrokerFakeMatchesTheRealRuntime keeps the two from drifting
// apart: every step of the contract lifecycle those tests rely on runs against
// both, built the way the server tests' testBrokerRuntime used to build the
// real one, and must give the outcome the step names on each.

// parityCall answers a call to the calendar tool.
type parityCall func(ctx context.Context, call session.ToolCall) (session.ToolResult, error)

// answerOK is the call func of the server tests' testBrokerRuntime.
func answerOK(context.Context, session.ToolCall) (session.ToolResult, error) {
	return session.NewToolResult("call", "ok"), nil
}

// parityBroker is one broker runtime under test.
type parityBroker struct {
	brokercontract.Service
	close func() error
}

// parityBrokers builds each runtime under test with the one-tool calendar
// catalogue.
var parityBrokers = []struct {
	name  string
	build func(t *testing.T, call parityCall) parityBroker
}{
	{name: "brokerfake", build: func(t *testing.T, call parityCall) parityBroker {
		runtime := brokerfake.New(brokerfake.CalendarRoutes(), func(ctx context.Context, _ session.SessionID, _ string, in session.ToolCall) (session.ToolResult, error) {
			return call(ctx, in)
		})
		t.Cleanup(func() { _ = runtime.Close() })
		return parityBroker{Service: runtime, close: runtime.Close}
	}},
	{name: "mcpbroker.Runtime", build: func(t *testing.T, call parityCall) parityBroker {
		declaration := mcpauthority.BrokerConfig{Routes: []permconfig.MCPServerProfile{{Name: "calendar", Auth: permconfig.MCPAuthProfile{Mode: "none"}}}}
		discovered := []adapterbroker.ToolDefinition{{Backend: "calendar", Name: "mcp__calendar__list", Schema: json.RawMessage(`{"type":"object"}`), ReadOnly: true}}
		catalogue, err := adapterbroker.Compile(declaration, discovered, nil)
		if err != nil {
			t.Fatal(err)
		}
		runtime, err := adapterbroker.New(catalogue, func(ctx context.Context, _ adapterbroker.SessionRef, _ string, in session.ToolCall) (session.ToolResult, error) {
			return call(ctx, in)
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.Close() })
		return parityBroker{Service: runtime, close: runtime.Close}
	}},
}

// outcome names err by the identity the contract gives it.
func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, brokercontract.ErrStateUnavailable):
		return "state unavailable"
	case errors.Is(err, brokercontract.ErrAttachmentClosed):
		return "attachment closed"
	case errors.Is(err, brokercontract.ErrAuthorizationNotFound):
		return "authorization not found"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

// parityWait bounds every wait of a scenario: a join, a cancellation or a call
// in flight that drifts into blocking fails the scenario within it instead of
// hanging the test binary.
const parityWait = 5 * time.Second

// parityRun records the outcomes of one scenario on one runtime.
type parityRun struct {
	t        *testing.T
	scenario string
	broker   string
	build    func(call parityCall) parityBroker
	log      []string
}

// ctx returns a context that expires after parityWait, for an operation that
// may wait: a join or a call in flight.
func (r *parityRun) ctx() context.Context {
	ctx, cancel := context.WithTimeout(r.t.Context(), parityWait)
	r.t.Cleanup(cancel)
	return ctx
}

// expired fails the scenario at step: something waited longer than
// parityWait.
func (r *parityRun) expired(step string) {
	r.t.Helper()
	r.t.Fatalf("scenario %q on %s, step %q: still waiting after %v", r.scenario, r.broker, step, parityWait)
}

// record logs step's outcome. An outcome that is a context deadline means a
// bounded wait expired, so the scenario fails there.
func (r *parityRun) record(step string, value any) {
	r.t.Helper()
	if err, ok := value.(error); ok && errors.Is(err, context.DeadlineExceeded) {
		r.expired(step)
	}
	r.log = append(r.log, step+": "+toString(value))
}

// recordDeadline logs the outcome of a step whose bounded wait is meant to
// run out: an expired deadline is its expected outcome, not a failure.
func (r *parityRun) recordDeadline(step string, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		r.log = append(r.log, step+": deadline exceeded")
		return
	}
	r.record(step, err)
}

// cancelled returns a context that is already cancelled.
func cancelled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// await returns what ch delivers, failing the scenario at step when nothing
// arrives within parityWait.
func await[T any](r *parityRun, step string, ch <-chan T) T {
	r.t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(parityWait):
		r.expired(step)
		panic("unreachable")
	}
}

func toString(value any) string {
	switch v := value.(type) {
	case error:
		return outcome(v)
	case nil:
		return "ok"
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	default:
		panic("toString: unexpected value")
	}
}

// attach records the outcome of an attachment and returns the handle.
func (r *parityRun) attach(step string, broker parityBroker, id session.SessionID) brokercontract.Attachment {
	attachment, got, err := broker.AttachSession(r.ctx(), id)
	if err != nil {
		r.record(step, err)
		return nil
	}
	r.record(step, string(got))
	return attachment
}

// call records the outcome of calling the attachment's calendar tool.
func (r *parityRun) call(step string, attachment brokercontract.Attachment) {
	r.record(step, invoke(r.ctx(), attachment))
}

func invoke(ctx context.Context, attachment brokercontract.Attachment) error {
	tools := attachment.Tools()
	if len(tools) != 1 {
		return errors.New("want one tool")
	}
	result, err := tools[0].Execute(ctx, session.NewToolCall("parity", tools[0].Spec().Name, json.RawMessage(`{}`)), tool.Environment{})
	if err == nil && result.IsError {
		return errors.New("tool error")
	}
	return err
}

// blockingCall is a call func whose calls wait for release (or for their
// context), after closing entered once. release is safe to call more than
// once, and the test's cleanup calls it, so no call outlives the test.
func (r *parityRun) blockingCall() (parityCall, <-chan struct{}, func()) {
	entered := make(chan struct{})
	released := make(chan struct{})
	var enter, leave sync.Once
	release := func() { leave.Do(func() { close(released) }) }
	r.t.Cleanup(release)
	return func(ctx context.Context, _ session.ToolCall) (session.ToolResult, error) {
		enter.Do(func() { close(entered) })
		select {
		case <-released:
			return session.NewToolResult("call", "ok"), nil
		case <-ctx.Done():
			return session.ToolResult{}, ctx.Err()
		}
	}, entered, release
}

// drainingCall is a call func whose calls, once their context is cancelled,
// close cancelled and still wait for release before they return: a runtime
// that cancels calls without waiting for them to drain returns before
// release. A call that is never cancelled returns ok at release. release is
// safe to call more than once, and the test's cleanup calls it.
func (r *parityRun) drainingCall() (call parityCall, entered, cancelled <-chan struct{}, release func()) {
	enteredCh := make(chan struct{})
	cancelledCh := make(chan struct{})
	released := make(chan struct{})
	var enter, cancel, leave sync.Once
	release = func() { leave.Do(func() { close(released) }) }
	r.t.Cleanup(release)
	return func(ctx context.Context, _ session.ToolCall) (session.ToolResult, error) {
		enter.Do(func() { close(enteredCh) })
		select {
		case <-released:
			return session.NewToolResult("call", "ok"), nil
		case <-ctx.Done():
			cancel.Do(func() { close(cancelledCh) })
			<-released
			return session.ToolResult{}, ctx.Err()
		}
	}, enteredCh, cancelledCh, release
}

// releaseAfterCancel returns a release step for waitsFor that first records
// that the call in flight saw its cancellation, then lets it return.
func (r *parityRun) releaseAfterCancel(cancelled <-chan struct{}, release func()) func() {
	return func() {
		await(r, "call sees its cancellation", cancelled)
		r.record("call cancelled", true)
		release()
	}
}

// waitsFor reports whether op is still running after a short wait, then lets
// it finish by calling release and records op's outcome.
func (r *parityRun) waitsFor(step string, release func(), op func(context.Context) error) {
	r.t.Helper()
	done := make(chan error, 1)
	ctx := r.ctx()
	go func() { done <- op(ctx) }()
	select {
	case err := <-done:
		r.record(step+" waited", false)
		r.record(step, err)
		release()
		return
	case <-time.After(50 * time.Millisecond):
	}
	r.record(step+" waited", true)
	release()
	r.record(step, await(r, step, done))
}

// callInFlight starts a call through attachment and returns its outcome
// channel once the call func has entered.
func (r *parityRun) callInFlight(attachment brokercontract.Attachment, entered <-chan struct{}) <-chan error {
	r.t.Helper()
	called := make(chan error, 1)
	ctx := r.ctx()
	go func() { called <- invoke(ctx, attachment) }()
	await(r, "call enters the tool", entered)
	return called
}

var parityScenarios = []struct {
	name string
	run  func(r *parityRun)
	want []string
}{{
	name: "attach by logical ID, then a second attach to the same incarnation",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		first := r.attach("attach", broker, "parity-session")
		second := r.attach("attach again", broker, "parity-session")
		r.record("same binding", first.Binding() == second.Binding())
		tools := first.Tools()
		r.record("catalogue", strings.Join([]string{tools[0].Spec().Name, toString(tools[0].ReadOnly())}, " read-only="))
		r.call("call first", first)
		r.call("call second", second)
		r.record("commit first", first.Commit(r.ctx()))
		r.record("commit second", second.Commit(r.ctx()))
		r.record("query tool", first.CallMcpWithQueryTool() == nil)
	},
	want: []string{"attach: created", "attach again: reattached", "same binding: true", "catalogue: mcp__calendar__list read-only=true", "call first: ok", "call second: ok", "commit first: ok", "commit second: ok", "query tool: true"},
}, {
	name: "Abort rolls back a provisional creation",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		r.record("abort", creator.Abort(r.ctx()))
		r.call("call aborted", creator)
		again := r.attach("attach after abort", broker, "parity-session")
		r.record("same binding", creator.Binding() == again.Binding())
	},
	want: []string{"attach: created", "abort: ok", "call aborted: attachment closed", "attach after abort: created", "same binding: false"},
}, {
	name: "Abort keeps a creation a peer has observed",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		peer := r.attach("peer attach", broker, "parity-session")
		r.record("abort creator", creator.Abort(r.ctx()))
		r.call("call peer", peer)
		again := r.attach("attach after abort", broker, "parity-session")
		r.record("same binding", peer.Binding() == again.Binding())
	},
	want: []string{"attach: created", "peer attach: reattached", "abort creator: ok", "call peer: ok", "attach after abort: reattached", "same binding: true"},
}, {
	name: "Abort after Commit only closes the handle",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		r.record("commit", creator.Commit(r.ctx()))
		r.record("abort", creator.Abort(r.ctx()))
		r.record("abort again", creator.Abort(r.ctx()))
		r.attach("attach after abort", broker, "parity-session")
	},
	want: []string{"attach: created", "commit: ok", "abort: ok", "abort again: ok", "attach after abort: reattached"},
}, {
	name: "Close releases only its own handle",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		first := r.attach("attach", broker, "parity-session")
		second := r.attach("attach again", broker, "parity-session")
		closed, err := first.Close(r.ctx())
		r.record("close", err)
		r.record("close outcome", string(closed))
		closed, err = first.Close(r.ctx())
		r.record("close again", err)
		r.record("close again outcome", string(closed))
		r.call("call closed", first)
		r.record("commit closed", first.Commit(r.ctx()))
		r.call("call peer", second)
		r.attach("attach after close", broker, "parity-session")
	},
	want: []string{"attach: created", "attach again: reattached", "close: ok", "close outcome: closed", "close again: ok", "close again outcome: already_closed", "call closed: attachment closed", "commit closed: attachment closed", "call peer: ok", "attach after close: reattached"},
}, {
	name: "Close joins a call in flight",
	run: func(r *parityRun) {
		call, entered, release := r.blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		called := r.callInFlight(attachment, entered)
		r.waitsFor("close", release, func(ctx context.Context) error {
			_, err := attachment.Close(ctx)
			return err
		})
		r.record("call in flight", await(r, "call in flight", called))
	},
	want: []string{"attach: created", "close waited: true", "close: ok", "call in flight: ok"},
}, {
	name: "Abort joins a call in flight",
	run: func(r *parityRun) {
		call, entered, release := r.blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		r.record("commit", attachment.Commit(r.ctx()))
		called := r.callInFlight(attachment, entered)
		r.waitsFor("abort", release, attachment.Abort)
		r.record("call in flight", await(r, "call in flight", called))
	},
	want: []string{"attach: created", "commit: ok", "abort waited: true", "abort: ok", "call in flight: ok"},
}, {
	name: "DeleteSession cancels the calls in flight and invalidates every handle",
	run: func(r *parityRun) {
		call, entered, cancelled, release := r.drainingCall()
		broker := r.build(call)
		first := r.attach("attach", broker, "parity-session")
		r.record("commit", first.Commit(r.ctx()))
		second := r.attach("attach again", broker, "parity-session")
		called := r.callInFlight(first, entered)
		var deleted brokercontract.DeleteOutcome
		r.waitsFor("delete", r.releaseAfterCancel(cancelled, release), func(ctx context.Context) error {
			var err error
			deleted, err = broker.DeleteSession(ctx, "parity-session")
			return err
		})
		r.record("delete outcome", string(deleted))
		r.record("call in flight", await(r, "call in flight", called))
		r.call("call first", first)
		r.call("call second", second)
		r.record("commit second", second.Commit(r.ctx()))
		closed, err := second.Close(r.ctx())
		r.record("close second", err)
		r.record("close second outcome", string(closed))
		deleted, err = broker.DeleteSession(r.ctx(), "parity-session")
		r.record("delete again", err)
		r.record("delete again outcome", string(deleted))
		again := r.attach("attach after delete", broker, "parity-session")
		r.record("same binding", first.Binding() == again.Binding())
	},
	want: []string{"attach: created", "commit: ok", "attach again: reattached", "delete waited: true", "call cancelled: true", "delete: ok", "delete outcome: deleted", "call in flight: canceled", "call first: state unavailable", "call second: state unavailable", "commit second: state unavailable", "close second: ok", "close second outcome: closed", "delete again: ok", "delete again outcome: not_found", "attach after delete: created", "same binding: false"},
}, {
	name: "Abort of a provisional creation cancels and joins a call in flight",
	run: func(r *parityRun) {
		call, entered, cancelled, release := r.drainingCall()
		broker := r.build(call)
		creator := r.attach("attach", broker, "parity-session")
		called := r.callInFlight(creator, entered)
		r.waitsFor("abort", r.releaseAfterCancel(cancelled, release), creator.Abort)
		r.record("call in flight", await(r, "call in flight", called))
		r.attach("attach after abort", broker, "parity-session")
	},
	want: []string{"attach: created", "abort waited: true", "call cancelled: true", "abort: ok", "call in flight: canceled", "attach after abort: created"},
}, {
	name: "a bounded Close gives up on a call that does not drain",
	run: func(r *parityRun) {
		call, entered, release := r.blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		called := r.callInFlight(attachment, entered)
		ctx, cancel := context.WithTimeout(r.ctx(), 50*time.Millisecond)
		defer cancel()
		closed, err := attachment.Close(ctx)
		r.recordDeadline("bounded close", err)
		r.record("bounded close outcome", string(closed))
		release()
		r.record("call in flight", await(r, "call in flight", called))
		closed, err = attachment.Close(r.ctx())
		r.record("close again", err)
		r.record("close again outcome", string(closed))
	},
	want: []string{"attach: created", "bounded close: deadline exceeded", "bounded close outcome: closed", "call in flight: ok", "close again: ok", "close again outcome: already_closed"},
}, {
	name: "Commit after DeleteSession finds no state",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		_, err := broker.DeleteSession(r.ctx(), "parity-session")
		r.record("delete", err)
		r.record("commit", creator.Commit(r.ctx()))
	},
	want: []string{"attach: created", "delete: ok", "commit: state unavailable"},
}, {
	name: "runtime Close ends every session",
	run: func(r *parityRun) {
		call, entered, cancelled, release := r.drainingCall()
		broker := r.build(call)
		first := r.attach("attach one", broker, "parity-one")
		r.record("commit one", first.Commit(r.ctx()))
		second := r.attach("attach two", broker, "parity-two")
		called := r.callInFlight(first, entered)
		r.waitsFor("close runtime", r.releaseAfterCancel(cancelled, release), func(context.Context) error { return broker.close() })
		r.record("call in flight", await(r, "call in flight", called))
		r.call("call one", first)
		r.call("call two", second)
		r.record("commit two", second.Commit(r.ctx()))
		r.attach("attach after close", broker, "parity-one")
		_, err := broker.DeleteSession(r.ctx(), "parity-one")
		r.record("delete after close", err)
		closed, err := first.Close(r.ctx())
		r.record("close handle", err)
		r.record("close handle outcome", string(closed))
		r.record("close runtime again", broker.close())
	},
	want: []string{"attach one: created", "commit one: ok", "attach two: created", "close runtime waited: false", "close runtime: ok", "call cancelled: true", "call in flight: canceled", "call one: state unavailable", "call two: state unavailable", "commit two: state unavailable", "attach after close: state unavailable", "delete after close: state unavailable", "close handle: ok", "close handle outcome: closed", "close runtime again: ok"},
}, {
	name: "invalid session IDs are refused with the contract rule",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		for _, tc := range []struct {
			label string
			id    session.SessionID
		}{
			{"empty", ""}, {"control byte", "invalid\x00id"}, {"non-ASCII", "é"}, {"boundary space", " id"},
			{"oversized", session.SessionID(strings.Repeat("a", brokercontract.MaxLogicalSessionIDBytes+1))},
		} {
			r.record(tc.label+" valid", brokercontract.ValidLogicalSessionID(tc.id))
			r.attach(tc.label+" attach", broker, tc.id)
			deleted, err := broker.DeleteSession(r.ctx(), tc.id)
			r.record(tc.label+" delete", err)
			r.record(tc.label+" delete outcome", string(deleted))
		}
		r.attach("attach at the byte limit", broker, session.SessionID(strings.Repeat("a", brokercontract.MaxLogicalSessionIDBytes)))
	},
	want: slices.Concat(
		[]string{"empty valid: false", "empty attach: error", "empty delete: ok", "empty delete outcome: not_found"},
		[]string{"control byte valid: false", "control byte attach: error", "control byte delete: ok", "control byte delete outcome: not_found"},
		[]string{"non-ASCII valid: false", "non-ASCII attach: error", "non-ASCII delete: ok", "non-ASCII delete outcome: not_found"},
		[]string{"boundary space valid: false", "boundary space attach: error", "boundary space delete: ok", "boundary space delete outcome: not_found"},
		[]string{"oversized valid: false", "oversized attach: error", "oversized delete: ok", "oversized delete outcome: not_found"},
		[]string{"attach at the byte limit: created"},
	),
}, {
	name: "a restarted runtime issues a binding of its own",
	run: func(r *parityRun) {
		before := r.attach("attach", r.build(answerOK), "parity-session")
		after := r.attach("attach after restart", r.build(answerOK), "parity-session")
		r.record("same binding", before.Binding() == after.Binding())
	},
	want: []string{"attach: created", "attach after restart: created", "same binding: false"},
}, {
	name: "authorization and enrollment know nothing without a backend",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		attachment := r.attach("attach", broker, "parity-session")
		unknown := session.ExternalAuthorization{ID: "unknown", Binding: "unknown-binding", ExpiresAt: time.Now().Add(time.Hour)}
		_, err := attachment.PrepareGrantedAuthorization(r.ctx(), session.PendingAuthorization{Authorization: unknown, Call: session.NewToolCall("parked", "mcp__calendar__list", json.RawMessage(`{}`))})
		r.record("prepare granted authorization", err)
		_, err = attachment.PresentAuthorization(r.ctx(), unknown)
		r.record("present authorization", err)
		_, err = attachment.AuthorizationStatus(r.ctx(), unknown)
		r.record("authorization status", err)
		_, err = attachment.CancelAuthorization(r.ctx(), unknown)
		r.record("cancel authorization", err)
		_, err = attachment.BeginWorkspaceEnrollment(r.ctx())
		r.record("begin enrollment", err)
		ref := brokercontract.WorkspaceEnrollmentRef{ID: "enrollment-unknown", RequiredServices: 1, ExpiresAt: time.Now().Add(time.Hour)}
		_, err = attachment.ObserveWorkspaceEnrollment(r.ctx(), ref)
		r.record("observe enrollment", err)
		_, err = attachment.CancelWorkspaceEnrollment(r.ctx(), ref)
		r.record("cancel enrollment", err)
		_, err = attachment.ObserveWorkspaceEnrollment(r.ctx(), brokercontract.WorkspaceEnrollmentRef{})
		r.record("observe invalid ref", err)
		r.record("reset enrollment", attachment.ResetWorkspaceEnrollment(r.ctx()))
		reporter, ok := attachment.(brokercontract.CompletedEnrollmentAttachment)
		r.record("reports completed enrollment", ok)
		if ok {
			_, completed := reporter.CompletedWorkspaceCatalogue()
			r.record("completed enrollment", completed)
		}
	},
	want: []string{"attach: created", "prepare granted authorization: authorization not found", "present authorization: authorization not found", "authorization status: authorization not found", "cancel authorization: authorization not found", "begin enrollment: error", "observe enrollment: state unavailable", "cancel enrollment: authorization not found", "observe invalid ref: error", "reset enrollment: ok", "reports completed enrollment: true", "completed enrollment: false"},
}, {
	name: "a cancelled context is refused before anything else",
	run: func(r *parityRun) {
		// The call func honours its context: with one that ignores it, the
		// real runtime usually runs a call whose context is already
		// cancelled (its opCtx.Err check races context.AfterFunc), so the
		// outcome would not be deterministic.
		call, _, _ := r.blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		ctx := cancelled()
		_, _, err := broker.AttachSession(ctx, "parity-session")
		r.record("attach", err)
		_, err = broker.DeleteSession(ctx, "parity-session")
		r.record("delete", err)
		r.record("call", invoke(ctx, attachment))
		r.recordAttachmentMethods(ctx, attachment)
		r.record("commit", attachment.Commit(ctx))
		r.record("abort", attachment.Abort(ctx))
		_, err = attachment.Close(ctx)
		r.record("close", err)
		_, err = attachment.Close(r.ctx())
		r.record("close with a live context", err)
	},
	want: slices.Concat(
		[]string{"attach: created", "attach: canceled", "delete: canceled", "call: canceled"},
		attachmentMethodOutcomes("canceled", "canceled", "canceled"),
		[]string{"commit: canceled", "abort: canceled", "close: canceled", "close with a live context: ok"},
	),
}, {
	name: "authorization and enrollment on a closed handle",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		attachment := r.attach("attach", broker, "parity-session")
		_, err := attachment.Close(r.ctx())
		r.record("close", err)
		r.recordAttachmentMethods(r.ctx(), attachment)
	},
	want: slices.Concat([]string{"attach: created", "close: ok"}, attachmentMethodOutcomes("attachment closed", "attachment closed", "attachment closed")),
}, {
	name: "authorization and enrollment on a deleted session",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		attachment := r.attach("attach", broker, "parity-session")
		_, err := broker.DeleteSession(r.ctx(), "parity-session")
		r.record("delete", err)
		r.recordAttachmentMethods(r.ctx(), attachment)
	},
	want: slices.Concat([]string{"attach: created", "delete: ok"}, attachmentMethodOutcomes("state unavailable", "state unavailable", "state unavailable")),
}}

// recordAttachmentMethods records every authorization and enrollment method
// of attachment under ctx, with a reference no transaction has.
func (r *parityRun) recordAttachmentMethods(ctx context.Context, attachment brokercontract.Attachment) {
	unknown := session.ExternalAuthorization{ID: "unknown", Binding: "unknown-binding", ExpiresAt: time.Now().Add(time.Hour)}
	ref := brokercontract.WorkspaceEnrollmentRef{ID: "enrollment-unknown", RequiredServices: 1, ExpiresAt: time.Now().Add(time.Hour)}
	_, err := attachment.PrepareGrantedAuthorization(ctx, session.PendingAuthorization{Authorization: unknown})
	r.record("prepare granted authorization", err)
	_, err = attachment.PresentAuthorization(ctx, unknown)
	r.record("present authorization", err)
	_, err = attachment.AuthorizationStatus(ctx, unknown)
	r.record("authorization status", err)
	_, err = attachment.CancelAuthorization(ctx, unknown)
	r.record("cancel authorization", err)
	r.record("reset enrollment", attachment.ResetWorkspaceEnrollment(ctx))
	_, err = attachment.BeginWorkspaceEnrollment(ctx)
	r.record("begin enrollment", err)
	_, err = attachment.ObserveWorkspaceEnrollment(ctx, ref)
	r.record("observe enrollment", err)
	_, err = attachment.CancelWorkspaceEnrollment(ctx, ref)
	r.record("cancel enrollment", err)
	_, err = attachment.ObserveWorkspaceEnrollment(ctx, brokercontract.WorkspaceEnrollmentRef{})
	r.record("observe invalid ref", err)
}

// attachmentMethodOutcomes is what recordAttachmentMethods logs when every
// authorization method answers auth, every enrollment method enrollment, and
// observing an invalid reference invalid.
func attachmentMethodOutcomes(auth, enrollment, invalid string) []string {
	return []string{
		"prepare granted authorization: " + auth, "present authorization: " + auth, "authorization status: " + auth, "cancel authorization: " + auth,
		"reset enrollment: " + enrollment, "begin enrollment: " + enrollment, "observe enrollment: " + enrollment, "cancel enrollment: " + enrollment,
		"observe invalid ref: " + invalid,
	}
}

// TestBrokerFakeMatchesTheRealRuntime runs each lifecycle scenario on
// brokerfake and on the real broker runtime, and requires the outcomes the
// scenario names from both.
func TestBrokerFakeMatchesTheRealRuntime(t *testing.T) {
	for _, scenario := range parityScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			got := map[string][]string{}
			for _, broker := range parityBrokers {
				t.Run(broker.name, func(t *testing.T) {
					run := &parityRun{t: t, scenario: scenario.name, broker: broker.name, build: func(call parityCall) parityBroker { return broker.build(t, call) }}
					scenario.run(run)
					got[broker.name] = run.log
					if !slices.Equal(run.log, scenario.want) {
						t.Errorf("outcomes:\n got  %q\n want %q", run.log, scenario.want)
					}
				})
			}
			// A runtime whose scenario stopped at an expired wait has no log
			// to compare; its failure already names the step.
			if len(got) == len(parityBrokers) && !slices.Equal(got[parityBrokers[0].name], got[parityBrokers[1].name]) {
				t.Errorf("brokerfake and the real runtime differ:\n %s: %q\n %s: %q", parityBrokers[0].name, got[parityBrokers[0].name], parityBrokers[1].name, got[parityBrokers[1].name])
			}
		})
	}
}
