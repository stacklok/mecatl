package session_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/session"
)

func TestModelResponseRequestedCallsSubmitLoadAndSettlement(t *testing.T) {
	h, s, p := newIteratorSession(t)
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	mustBatch(t, b.ReplaceModelBinding(run.SessionID(), session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	submitBatch(t, s, b)
	names := []string{" exact name/尾 \n", "tool", "tool", "other"}
	reasons := []session.ToolNotInvokedReason{session.ToolNotInvokedUserDenied, session.ToolNotInvokedUnavailable, session.ToolNotInvokedInfrastructureFailed, session.ToolNotInvokedPolicyRejected}
	var requests []session.ModelRequestID
	var responses []int
	var calls []session.RequestedCallID
	for range 2 {
		request := addInteractionRequest(t, s, run, nil, nil)
		requests = append(requests, request)
		b = beginBatch(t, s)
		// Invalid UTF-8 and empty names are rejected; repeated identical calls and
		// malformed arguments are retained observations, with kernel IDs owning
		// occurrence identity.
		if err := b.AddModelResponse(request, session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{{Call: &session.RequestedCall{Name: "\xff"}}}}); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("invalid call name: %v", err)
		}
		if err := b.AddModelResponse(request, session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{{Call: &session.RequestedCall{Name: ""}}}}); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("empty call name: %v", err)
		}
		response := session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: richContent()}}}}
		for _, name := range names {
			response.Items = append(response.Items, session.ResponseItem{Call: &session.RequestedCall{Name: name, Arguments: []byte{0xff, '{', 0}}})
		}
		mustBatch(t, b.AddModelResponse(request, response))
		response.Items[1].Call.Name = "changed"
		clear(response.Items[1].Call.Arguments)
		submitBatch(t, s, b)
		responses = append(responses, s.Snapshot().RecordCount()-1)
		accepted, _ := s.Snapshot().RecordAt(responses[len(responses)-1]).ModelResponse()
		b = beginBatch(t, s)
		for i, reason := range reasons {
			call := accepted.CallAt(i).ID()
			calls = append(calls, call)
			mustBatch(t, b.AddToolDisposition(call, session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}, Diagnostic: new("private diagnostic")}))
			if err := b.AddToolDisposition(call, session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}}); !errors.Is(err, session.ErrTransition) {
				t.Fatalf("duplicate kernel settlement: %v", err)
			}
		}
		submitBatch(t, s, b)
	}
	if calls[0] == calls[1] || calls[1] == calls[2] || calls[0] == calls[4] {
		t.Fatal("call names replaced kernel occurrence identities")
	}
	for seam, candidate := range iteratorSessions(t, h, s, p) {
		t.Run(seam, func(t *testing.T) {
			snapshot := candidate.Snapshot()
			for r, position := range responses {
				response, ok := snapshot.RecordAt(position).ModelResponse()
				if !ok || response.RequestID() != requests[r] || response.CallCount() != len(names) {
					t.Fatal("response scope/call count")
				}
				for i, name := range names {
					call := response.CallAt(i)
					data, ok := response.Items().At(i + 1).Call()
					if !ok || data.Name() != name || call.Name() != name || call.ID() != calls[r*4+i] || call.ID().RequestID() != requests[r] || !bytes.Equal(call.Arguments().Copy(), []byte{0xff, '{', 0}) {
						t.Fatal("call name, kernel identity or opaque payload changed")
					}
					clear(call.Arguments().Copy())
					if n := testing.AllocsPerRun(100, func() {
						if call.Name() != name || data.Name() != name {
							panic("call name")
						}
					}); n != 0 {
						t.Fatalf("call name getter allocated %g times", n)
					}
					joined, ok := snapshot.RunAt(0).ToolCalls().ByID(call.ID())
					if !ok || joined.RequestedCall().Name() != name {
						t.Fatal("tool join changed original call name")
					}
					disposition, ok := joined.Disposition()
					notInvoked, not := disposition.NotInvoked()
					settlement, settled := joined.Settlement()
					if !ok || !not || notInvoked.Reason() != reasons[i] || !settled || settlement.Category() != session.ToolSettlementNotInvoked {
						t.Fatal("new reason changed kernel settlement")
					}
				}
			}
		})
	}
	if (session.RequestedCallView{}).Name() != "" || (session.RequestedCallDataView{}).Name() != "" {
		t.Fatal("zero requested call view")
	}
}
