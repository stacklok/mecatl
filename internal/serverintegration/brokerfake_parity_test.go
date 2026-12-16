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

// parityRun records the outcomes of one scenario on one runtime.
type parityRun struct {
	t     *testing.T
	build func(call parityCall) parityBroker
	log   []string
}

func (r *parityRun) record(step string, value any) {
	r.log = append(r.log, step+": "+toString(value))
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
	attachment, got, err := broker.AttachSession(r.t.Context(), id)
	if err != nil {
		r.record(step, err)
		return nil
	}
	r.record(step, string(got))
	return attachment
}

// call records the outcome of calling the attachment's calendar tool.
func (r *parityRun) call(step string, attachment brokercontract.Attachment) {
	r.record(step, invoke(r.t.Context(), attachment))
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

// blockingCall is a call func whose calls wait for release, after closing
// entered once.
func blockingCall() (parityCall, <-chan struct{}, chan<- struct{}) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	return func(context.Context, session.ToolCall) (session.ToolResult, error) {
		once.Do(func() { close(entered) })
		<-release
		return session.NewToolResult("call", "ok"), nil
	}, entered, release
}

// waitsFor reports whether op is still running after a short wait, then lets
// it finish by closing release and records op's outcome.
func (r *parityRun) waitsFor(step string, release chan<- struct{}, op func() error) {
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		r.record(step+" waited", false)
		r.record(step, err)
		close(release)
		return
	case <-time.After(50 * time.Millisecond):
	}
	r.record(step+" waited", true)
	close(release)
	r.record(step, <-done)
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
		r.record("commit first", first.Commit(r.t.Context()))
		r.record("commit second", second.Commit(r.t.Context()))
		r.record("query tool", first.CallMcpWithQueryTool() == nil)
	},
	want: []string{"attach: created", "attach again: reattached", "same binding: true", "catalogue: mcp__calendar__list read-only=true", "call first: ok", "call second: ok", "commit first: ok", "commit second: ok", "query tool: true"},
}, {
	name: "Abort rolls back a provisional creation",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		r.record("abort", creator.Abort(r.t.Context()))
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
		r.record("abort creator", creator.Abort(r.t.Context()))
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
		r.record("commit", creator.Commit(r.t.Context()))
		r.record("abort", creator.Abort(r.t.Context()))
		r.record("abort again", creator.Abort(r.t.Context()))
		r.attach("attach after abort", broker, "parity-session")
	},
	want: []string{"attach: created", "commit: ok", "abort: ok", "abort again: ok", "attach after abort: reattached"},
}, {
	name: "Close releases only its own handle",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		first := r.attach("attach", broker, "parity-session")
		second := r.attach("attach again", broker, "parity-session")
		closed, err := first.Close(r.t.Context())
		r.record("close", err)
		r.record("close outcome", string(closed))
		closed, err = first.Close(r.t.Context())
		r.record("close again", err)
		r.record("close again outcome", string(closed))
		r.call("call closed", first)
		r.record("commit closed", first.Commit(r.t.Context()))
		r.call("call peer", second)
		r.attach("attach after close", broker, "parity-session")
	},
	want: []string{"attach: created", "attach again: reattached", "close: ok", "close outcome: closed", "close again: ok", "close again outcome: already_closed", "call closed: attachment closed", "commit closed: attachment closed", "call peer: ok", "attach after close: reattached"},
}, {
	name: "Close joins a call in flight",
	run: func(r *parityRun) {
		call, entered, release := blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		called := make(chan error, 1)
		go func() { called <- invoke(context.Background(), attachment) }()
		<-entered
		r.waitsFor("close", release, func() error {
			_, err := attachment.Close(context.Background())
			return err
		})
		r.record("call in flight", <-called)
	},
	want: []string{"attach: created", "close waited: true", "close: ok", "call in flight: ok"},
}, {
	name: "Abort joins a call in flight",
	run: func(r *parityRun) {
		call, entered, release := blockingCall()
		broker := r.build(call)
		attachment := r.attach("attach", broker, "parity-session")
		r.record("commit", attachment.Commit(r.t.Context()))
		called := make(chan error, 1)
		go func() { called <- invoke(context.Background(), attachment) }()
		<-entered
		r.waitsFor("abort", release, func() error { return attachment.Abort(context.Background()) })
		r.record("call in flight", <-called)
	},
	want: []string{"attach: created", "commit: ok", "abort waited: true", "abort: ok", "call in flight: ok"},
}, {
	name: "DeleteSession cancels the calls in flight and invalidates every handle",
	run: func(r *parityRun) {
		entered := make(chan struct{})
		var once sync.Once
		broker := r.build(func(ctx context.Context, _ session.ToolCall) (session.ToolResult, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return session.ToolResult{}, ctx.Err()
		})
		first := r.attach("attach", broker, "parity-session")
		r.record("commit", first.Commit(r.t.Context()))
		second := r.attach("attach again", broker, "parity-session")
		called := make(chan error, 1)
		go func() { called <- invoke(context.Background(), first) }()
		<-entered
		deleted, err := broker.DeleteSession(r.t.Context(), "parity-session")
		r.record("delete", err)
		r.record("delete outcome", string(deleted))
		r.record("call in flight", <-called)
		r.call("call first", first)
		r.call("call second", second)
		r.record("commit second", second.Commit(r.t.Context()))
		closed, err := second.Close(r.t.Context())
		r.record("close second", err)
		r.record("close second outcome", string(closed))
		deleted, err = broker.DeleteSession(r.t.Context(), "parity-session")
		r.record("delete again", err)
		r.record("delete again outcome", string(deleted))
		again := r.attach("attach after delete", broker, "parity-session")
		r.record("same binding", first.Binding() == again.Binding())
	},
	want: []string{"attach: created", "commit: ok", "attach again: reattached", "delete: ok", "delete outcome: deleted", "call in flight: canceled", "call first: state unavailable", "call second: state unavailable", "commit second: state unavailable", "close second: ok", "close second outcome: closed", "delete again: ok", "delete again outcome: not_found", "attach after delete: created", "same binding: false"},
}, {
	name: "Commit after DeleteSession finds no state",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		creator := r.attach("attach", broker, "parity-session")
		_, err := broker.DeleteSession(r.t.Context(), "parity-session")
		r.record("delete", err)
		r.record("commit", creator.Commit(r.t.Context()))
	},
	want: []string{"attach: created", "delete: ok", "commit: state unavailable"},
}, {
	name: "runtime Close ends every session",
	run: func(r *parityRun) {
		broker := r.build(answerOK)
		first := r.attach("attach one", broker, "parity-one")
		r.record("commit one", first.Commit(r.t.Context()))
		second := r.attach("attach two", broker, "parity-two")
		r.record("close runtime", broker.close())
		r.call("call one", first)
		r.call("call two", second)
		r.record("commit two", second.Commit(r.t.Context()))
		r.attach("attach after close", broker, "parity-one")
		_, err := broker.DeleteSession(r.t.Context(), "parity-one")
		r.record("delete after close", err)
		closed, err := first.Close(r.t.Context())
		r.record("close handle", err)
		r.record("close handle outcome", string(closed))
		r.record("close runtime again", broker.close())
	},
	want: []string{"attach one: created", "commit one: ok", "attach two: created", "close runtime: ok", "call one: state unavailable", "call two: state unavailable", "commit two: state unavailable", "attach after close: state unavailable", "delete after close: state unavailable", "close handle: ok", "close handle outcome: closed", "close runtime again: ok"},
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
			deleted, err := broker.DeleteSession(r.t.Context(), tc.id)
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
		_, err := attachment.PresentAuthorization(r.t.Context(), unknown)
		r.record("present authorization", err)
		_, err = attachment.AuthorizationStatus(r.t.Context(), unknown)
		r.record("authorization status", err)
		_, err = attachment.CancelAuthorization(r.t.Context(), unknown)
		r.record("cancel authorization", err)
		_, err = attachment.BeginWorkspaceEnrollment(r.t.Context())
		r.record("begin enrollment", err)
		ref := brokercontract.WorkspaceEnrollmentRef{ID: "enrollment-unknown", RequiredServices: 1, ExpiresAt: time.Now().Add(time.Hour)}
		_, err = attachment.ObserveWorkspaceEnrollment(r.t.Context(), ref)
		r.record("observe enrollment", err)
		_, err = attachment.CancelWorkspaceEnrollment(r.t.Context(), ref)
		r.record("cancel enrollment", err)
		_, err = attachment.ObserveWorkspaceEnrollment(r.t.Context(), brokercontract.WorkspaceEnrollmentRef{})
		r.record("observe invalid ref", err)
		r.record("reset enrollment", attachment.ResetWorkspaceEnrollment(r.t.Context()))
		reporter, ok := attachment.(brokercontract.CompletedEnrollmentAttachment)
		r.record("reports completed enrollment", ok)
		if ok {
			_, completed := reporter.CompletedWorkspaceCatalogue()
			r.record("completed enrollment", completed)
		}
	},
	want: []string{"attach: created", "present authorization: authorization not found", "authorization status: authorization not found", "cancel authorization: authorization not found", "begin enrollment: error", "observe enrollment: state unavailable", "cancel enrollment: authorization not found", "observe invalid ref: error", "reset enrollment: ok", "reports completed enrollment: true", "completed enrollment: false"},
}}

// TestBrokerFakeMatchesTheRealRuntime runs each lifecycle scenario on
// brokerfake and on the real broker runtime, and requires the outcomes the
// scenario names from both.
func TestBrokerFakeMatchesTheRealRuntime(t *testing.T) {
	for _, scenario := range parityScenarios {
		t.Run(scenario.name, func(t *testing.T) {
			got := map[string][]string{}
			for _, broker := range parityBrokers {
				t.Run(broker.name, func(t *testing.T) {
					run := &parityRun{t: t, build: func(call parityCall) parityBroker { return broker.build(t, call) }}
					scenario.run(run)
					got[broker.name] = run.log
					if !slices.Equal(run.log, scenario.want) {
						t.Errorf("outcomes:\n got  %q\n want %q", run.log, scenario.want)
					}
				})
			}
			if !slices.Equal(got[parityBrokers[0].name], got[parityBrokers[1].name]) {
				t.Errorf("brokerfake and the real runtime differ:\n %s: %q\n %s: %q", parityBrokers[0].name, got[parityBrokers[0].name], parityBrokers[1].name, got[parityBrokers[1].name])
			}
		})
	}
}
