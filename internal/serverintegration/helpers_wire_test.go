package serverintegration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// scriptTool is a minimal Tool for the server tests: it records whether (and how
// many times) it ran and returns a fixed content body.
type scriptTool struct {
	name     string
	readOnly bool
	content  string
	executed atomic.Bool
	runCount atomic.Int64
}

func (s *scriptTool) Spec() tool.ToolSpec {
	return tool.ToolSpec{Name: s.name, Description: s.name + ": test tool", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (s *scriptTool) ReadOnly() bool { return s.readOnly }

func (s *scriptTool) Execute(_ context.Context, in session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	s.executed.Store(true)
	s.runCount.Add(1)
	return session.NewToolResult(in.ID, s.content), nil
}

func (s *scriptTool) ran() bool { return s.executed.Load() }

func (s *scriptTool) runs() int64 { return s.runCount.Load() }

// call builds a session.ToolCall.
func call(id, name, args string) session.ToolCall {
	return session.NewToolCall(session.ToolCallID(id), name, json.RawMessage(args))
}

// recvAll drains a Converse server stream until EOF.
func recvAll(t *testing.T, stream mecatlv1.HarnessService_ConverseClient) []*mecatlv1.Event {
	t.Helper()
	var out []*mecatlv1.Event
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		out = append(out, resp.GetEvent())
	}
}

// hasType reports whether any event has the given type string.
func hasType(evs []*mecatlv1.Event, ty string) bool {
	for _, e := range evs {
		if e.GetType() == ty {
			return true
		}
	}
	return false
}

// typesOf returns the type strings of the events, for failure messages.
func typesOf(evs []*mecatlv1.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.GetType()
	}
	return out
}

// lastResult returns the Result of the final result event, failing if none.
func lastResult(t *testing.T, evs []*mecatlv1.Event) *mecatlv1.Result {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].GetType() == "result" {
			return evs[i].GetResult()
		}
	}
	t.Fatalf("no result event in %v", typesOf(evs))
	return nil
}

// errorCodeOf extracts the stable ErrorInfo.Reason a typed server error carries,
// which is the DISAMBIGUATOR a client switches on: the coarse gRPC status alone
// cannot separate a scoped deployment refusal from version skew.
func errorCodeOf(t *testing.T, st *status.Status) string {
	t.Helper()
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	t.Fatalf("no ErrorInfo detail on the status: %v", st.Proto())
	return ""
}
