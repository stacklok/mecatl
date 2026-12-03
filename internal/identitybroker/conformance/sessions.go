package conformance

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

func runSessions(t *testing.T, factory serviceFactory) {
	ctx := context.Background()

	t.Run("open returns the session it opened", func(t *testing.T) {
		svc := factory(t)
		req := openRequest("hostS42", alice)
		s := mustOpen(t, svc, req)
		if s.ID == "" {
			t.Fatal("OpenSession returned an empty broker session ID")
		}
		want := identitybroker.Session{ID: s.ID, HostSessionID: req.HostSessionID, Incarnation: req.Incarnation, Owner: req.Owner}
		if s != want {
			t.Fatalf("OpenSession = %+v, want %+v", s, want)
		}
	})

	t.Run("repeated open returns the open session", func(t *testing.T) {
		svc := factory(t)
		first := mustOpen(t, svc, openRequest("hostS42", alice))
		again := mustOpen(t, svc, openRequest("hostS42", alice))
		if !SameSession(again, first) {
			t.Fatalf("repeated OpenSession = %+v, want %+v", again, first)
		}
	})

	t.Run("concurrent opens return one session", func(t *testing.T) {
		svc := factory(t)
		// Release every open at once, so an implementation that looks up and
		// inserts under separate locks is likely to open two sessions.
		const opens = 64
		var wg sync.WaitGroup
		start := make(chan struct{})
		got := make([]identitybroker.Session, opens)
		errs := make([]error, opens)
		for i := range opens {
			wg.Go(func() {
				<-start
				got[i], errs[i] = svc.OpenSession(ctx, openRequest("hostS42", alice))
			})
		}
		close(start)
		wg.Wait()
		for i := range opens {
			if errs[i] != nil {
				t.Fatalf("concurrent OpenSession %d: %v", i, errs[i])
			}
			if got[i] != got[0] {
				t.Fatalf("concurrent opens returned %+v and %+v, want one session", got[0], got[i])
			}
		}
		found, ok, err := svc.FindSession(ctx, findRequest("hostS42"))
		if err != nil || !ok || found != got[0] {
			t.Fatalf("FindSession after concurrent opens = %+v, %v, %v; want %+v, true, nil", found, ok, err, got[0])
		}
	})

	t.Run("open for another owner is refused", func(t *testing.T) {
		svc := factory(t)
		first := mustOpen(t, svc, openRequest("hostS42", alice))
		_, err := svc.OpenSession(ctx, openRequest("hostS42", bob))
		wantError(t, "OpenSession by another owner", err, identitybroker.CodePermissionDenied, identitybroker.ReasonSessionOwned)
		if again := mustOpen(t, svc, openRequest("hostS42", alice)); !SameSession(again, first) {
			t.Fatalf("after a refused open, OpenSession = %+v, want %+v", again, first)
		}
	})

	t.Run("open for another incarnation is refused", func(t *testing.T) {
		svc := factory(t)
		mustOpen(t, svc, openRequest("hostS42", alice))
		req := openRequest("hostS42", alice)
		req.Incarnation = incarnation("other")
		_, err := svc.OpenSession(ctx, req)
		wantError(t, "OpenSession for another incarnation", err, identitybroker.CodeAlreadyExists, "")
	})

	t.Run("host sessions get distinct broker sessions", func(t *testing.T) {
		svc := factory(t)
		a := mustOpen(t, svc, openRequest("hostS42", alice))
		b := mustOpen(t, svc, openRequest("hostS43", alice))
		if a.ID == b.ID {
			t.Fatalf("two host sessions share broker session %q", a.ID)
		}
	})

	t.Run("find returns the open session for its root host session", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		got, ok, err := svc.FindSession(ctx, findRequest("hostS42"))
		if err != nil || !ok || !SameSession(got, s) {
			t.Fatalf("FindSession = %+v, %v, %v; want %+v, true, nil", got, ok, err, s)
		}
		if _, ok, err := svc.FindSession(ctx, findRequest("hostS99")); err != nil || ok {
			t.Fatalf("FindSession(unknown) = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("unknown broker sessions are refused", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		unknown := s
		unknown.ID = s.ID + "-unknown"
		_, err := svc.RegisterAgent(ctx, registerRequest(unknown))
		wantError(t, "RegisterAgent in an unknown session", err, identitybroker.CodePermissionDenied, "")
		_, err = svc.AuthorizeCall(ctx, authorizeRequest(unknown.ID))
		wantError(t, "AuthorizeCall in an unknown session", err, identitybroker.CodePermissionDenied, "")
		err = svc.CloseSession(ctx, identitybroker.CloseSessionRequest{SessionID: unknown.ID, Reason: identitybroker.ReasonSessionClosed})
		wantError(t, "CloseSession of an unknown session", err, identitybroker.CodePermissionDenied, "")
	})

	t.Run("a session opened without a token has no grant", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		got, err := svc.AuthorizeCall(ctx, authorizeRequest(s.ID))
		wantError(t, "AuthorizeCall in a session without a grant", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonNoGrant)
		if !got.GatewayToken.IsZero() {
			t.Fatal("a refused AuthorizeCall returned a gateway token")
		}
		// A tools/list carries no tool, no arguments hash, and no tool call ID.
		list := authorizeRequest(s.ID)
		list.Method, list.Tool, list.ArgumentsSHA256, list.ToolCallID = identitybroker.MethodToolsList, "", "", ""
		_, err = svc.AuthorizeCall(ctx, list)
		wantError(t, "AuthorizeCall listing tools in a session without a grant", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonNoGrant)
	})

	t.Run("a rejection report for an attempt never issued is refused", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		req := authorizeRequest(s.ID)
		req.RejectedAttemptID = "att_unknown"
		_, err := svc.AuthorizeCall(ctx, req)
		wantError(t, "AuthorizeCall reporting an attempt never issued", err, identitybroker.CodePermissionDenied, identitybroker.ReasonDenied)
		mustClose(t, svc, s.ID)
		_, err = svc.AuthorizeCall(ctx, req)
		wantError(t, "AuthorizeCall reporting an attempt in a closed session", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
	})

	t.Run("registration under another owner is refused", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		req := registerRequest(s)
		req.Owner = bob
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent under another owner", err, identitybroker.CodePermissionDenied, "")
	})
}

func runClosedSessions(t *testing.T, factory serviceFactory) {
	ctx := context.Background()

	t.Run("a closed session refuses registration and calls with its reason", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		mustClose(t, svc, s.ID)
		_, err := svc.RegisterAgent(ctx, registerRequest(s))
		wantError(t, "RegisterAgent in a closed session", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
		_, err = svc.AuthorizeCall(ctx, authorizeRequest(s.ID))
		wantError(t, "AuthorizeCall in a closed session", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
	})

	t.Run("a registration naming its definition only by name passes validation", func(t *testing.T) {
		// Reaching the closed-session refusal shows validation accepted it.
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		mustClose(t, svc, s.ID)
		req := registerRequest(s)
		req.Definition = identitybroker.DefinitionRef{Name: "code-reviewer"}
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent naming only a definition name", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
	})

	t.Run("closing again succeeds", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		mustClose(t, svc, s.ID)
		mustClose(t, svc, s.ID)
	})

	t.Run("a closed session is not found", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		mustClose(t, svc, s.ID)
		if _, ok, err := svc.FindSession(ctx, findRequest("hostS42")); err != nil || ok {
			t.Fatalf("FindSession after close = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("closing a host session closes its broker session", func(t *testing.T) {
		const host = "hostS42"
		svc := factory(t)
		s := mustOpen(t, svc, openRequest(host, alice))
		if err := svc.CloseSession(ctx, closeHostRequest(host)); err != nil {
			t.Fatalf("CloseSession(host): %v", err)
		}
		if _, ok, err := svc.FindSession(ctx, findRequest(host)); err != nil || ok {
			t.Fatalf("FindSession after the host session's close = %v, %v; want false, nil", ok, err)
		}
		// The closed incarnation gets no new broker session, so an open that
		// started before the close cannot give it one.
		_, err := svc.OpenSession(ctx, openRequest(host, alice))
		wantError(t, "OpenSession of the closed host session", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
		_, err = svc.RegisterAgent(ctx, registerRequest(s))
		wantError(t, "RegisterAgent in the closed host session's broker session", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
		// A host session created again under the same ID is a new
		// incarnation, which opens.
		recreated := openRequest(host, alice)
		recreated.Incarnation = incarnation(host + " created again")
		again := mustOpen(t, svc, recreated)
		if again.ID == s.ID {
			t.Fatalf("the recreated host session reuses closed broker session %q", s.ID)
		}
		// Closing the closed incarnation again, or a host session with none,
		// succeeds, and leaves the recreated incarnation's broker session
		// open.
		for _, other := range []string{host, host, "hostS99"} {
			if err := svc.CloseSession(ctx, closeHostRequest(other)); err != nil {
				t.Fatalf("CloseSession(%s): %v", other, err)
			}
		}
		if found, ok, err := svc.FindSession(ctx, findRequest(host)); err != nil || !ok || found.ID != again.ID {
			t.Fatalf("FindSession after a late close of the closed incarnation = %+v, %v, %v; want %s open", found, ok, err, again.ID)
		}
	})

	t.Run("reopening opens a new session and the closed one stays closed", func(t *testing.T) {
		svc := factory(t)
		old := mustOpen(t, svc, openRequest("hostS42", alice))
		mustClose(t, svc, old.ID)
		reopened := mustOpen(t, svc, openRequest("hostS42", alice))
		if reopened.ID == old.ID {
			t.Fatalf("reopened broker session reuses closed ID %q", old.ID)
		}
		_, err := svc.RegisterAgent(ctx, registerRequest(old))
		wantError(t, "RegisterAgent in the closed session after reopening", err, identitybroker.CodeFailedPrecondition, identitybroker.ReasonSessionClosed)
	})
}

func runInvalidRequests(t *testing.T, factory serviceFactory) {
	ctx := context.Background()
	svc := factory(t)
	s := mustOpen(t, svc, openRequest("hostS42", alice))

	opens := map[string]func(*identitybroker.OpenSessionRequest){
		"no host session": func(r *identitybroker.OpenSessionRequest) { r.HostSessionID = "" },
		"no incarnation":  func(r *identitybroker.OpenSessionRequest) { r.Incarnation = "" },
		// The main agent registers with the session's incarnation, so a
		// session whose incarnation could never register is refused up front.
		"a malformed incarnation": func(r *identitybroker.OpenSessionRequest) { r.Incarnation = "inc_hostS43" },
		"no owner":                func(r *identitybroker.OpenSessionRequest) { r.Owner = identitybroker.Owner{} },
		"spaced host":             func(r *identitybroker.OpenSessionRequest) { r.HostSessionID = "host S42" },
	}
	for name, mutate := range opens {
		req := openRequest("hostS43", alice)
		mutate(&req)
		_, err := svc.OpenSession(ctx, req)
		wantError(t, "OpenSession with "+name, err, identitybroker.CodeInvalidArgument, "")
	}

	for name, host := range map[string]string{"no host session": "", "spaced host": "host S42", "control character": "host\x00S42"} {
		_, _, err := svc.FindSession(ctx, findRequest(host))
		wantError(t, "FindSession with "+name, err, identitybroker.CodeInvalidArgument, "")
	}

	closes := map[string]identitybroker.CloseSessionRequest{
		"no session":                        {Reason: identitybroker.ReasonSessionClosed},
		"no reason":                         {SessionID: s.ID},
		"unknown reason":                    {SessionID: s.ID, Reason: identitybroker.ReasonDenied},
		"both a session and a host session": {SessionID: s.ID, RootHostSessionID: "hostS42", Reason: identitybroker.ReasonSessionClosed},
		"spaced host session":               {RootHostSessionID: "host S42", RootHostIncarnation: incarnation("hostS42"), Reason: identitybroker.ReasonSessionClosed},
		"host session with no reason":       {RootHostSessionID: "hostS42", RootHostIncarnation: incarnation("hostS42")},
		"host session with no incarnation":  {RootHostSessionID: "hostS42", Reason: identitybroker.ReasonSessionClosed},
		"malformed host incarnation":        {RootHostSessionID: "hostS42", RootHostIncarnation: "inc_hostS42", Reason: identitybroker.ReasonSessionClosed},
		"session with a host incarnation":   {SessionID: s.ID, RootHostIncarnation: incarnation("hostS42"), Reason: identitybroker.ReasonSessionClosed},
	}
	for name, req := range closes {
		wantError(t, "CloseSession with "+name, svc.CloseSession(ctx, req), identitybroker.CodeInvalidArgument, "")
	}

	reports := map[string]func(*identitybroker.ReportCallRequest){
		"no broker session": func(r *identitybroker.ReportCallRequest) { r.SessionID = "" },
		"no attempt":        func(r *identitybroker.ReportCallRequest) { r.AttemptID = "" },
		"a dispatch outside its set": func(r *identitybroker.ReportCallRequest) {
			r.Dispatch = identitybroker.DispatchOutcome(identitybroker.OutcomeDenied)
		},
		"an outcome outside its set": func(r *identitybroker.ReportCallRequest) {
			r.Outcome = identitybroker.ObservedOutcome(identitybroker.OutcomeDenied)
		},
		"an outcome of no dispatch":      func(r *identitybroker.ReportCallRequest) { r.Dispatch = identitybroker.DispatchFailure },
		"an unknown late result":         func(r *identitybroker.ReportCallRequest) { r.LateResult = true },
		"a cause that is not a code":     func(r *identitybroker.ReportCallRequest) { r.Cause = "Bearer x" },
		"a dispatched call no outcome":   func(r *identitybroker.ReportCallRequest) { r.Outcome = "" },
		"a dispatch that is not a value": func(r *identitybroker.ReportCallRequest) { r.Dispatch = "sent" },
	}
	for name, mutate := range reports {
		req := callReportRequest(s.ID)
		mutate(&req)
		wantError(t, "ReportCall with "+name, svc.ReportCall(ctx, req), identitybroker.CodeInvalidArgument, "")
	}

	registers := map[string]func(*identitybroker.RegisterAgentRequest){
		"no session":                func(r *identitybroker.RegisterAgentRequest) { r.SessionID = "" },
		"no host session":           func(r *identitybroker.RegisterAgentRequest) { r.HostSessionID = "" },
		"no owner":                  func(r *identitybroker.RegisterAgentRequest) { r.Owner = identitybroker.Owner{} },
		"no incarnation":            func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = "" },
		"a path in the incarnation": func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = "inc/main" },
		"an unprefixed incarnation": func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = "main" },
		"a short inc_ incarnation":  func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = "inc_main" },
		"an uppercase inc_": func(r *identitybroker.RegisterAgentRequest) {
			r.Incarnation = "inc_" + strings.ToUpper(r.Incarnation[4:])
		},
		"a non-canonical inc_ ending": func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = r.Incarnation[:29] + "b" },
		"an over-length inc_":         func(r *identitybroker.RegisterAgentRequest) { r.Incarnation += "a" },
		"an over-length legacy_": func(r *identitybroker.RegisterAgentRequest) {
			r.Incarnation = "legacy_" + strings.Repeat("0f", 33)
		},
		"a short legacy_ incarnation": func(r *identitybroker.RegisterAgentRequest) { r.Incarnation = "legacy_" + strings.Repeat("0f", 31) },
		"a non-hex legacy_": func(r *identitybroker.RegisterAgentRequest) {
			r.Incarnation = "legacy_" + strings.Repeat("zz", 32)
		},
		"no definition":  func(r *identitybroker.RegisterAgentRequest) { r.Definition = identitybroker.DefinitionRef{} },
		"bad definition": func(r *identitybroker.RegisterAgentRequest) { r.Definition.Name = "../main" },
		"bad source":     func(r *identitybroker.RegisterAgentRequest) { r.Definition.Source = "../system" },
		"bad revision":   func(r *identitybroker.RegisterAgentRequest) { r.Definition.Revision = "v 1" },
		"bad parent": func(r *identitybroker.RegisterAgentRequest) {
			r.Parent.Subject = "spiffe://x/ y"
			r.ParentHostSessionID = r.HostSessionID
		},
		"a parent with no parent host session": func(r *identitybroker.RegisterAgentRequest) {
			r.Parent.Subject = "spiffe://agents.example.com/agent/ag_aaaaaaaaaaaaaaaaaaaaaaaaaa"
		},
		"a parent host session with no parent": func(r *identitybroker.RegisterAgentRequest) { r.ParentHostSessionID = r.HostSessionID },
	}
	// base32 has no 0, 1, 8, or 9.
	for _, digit := range "0189" {
		registers["an inc_ containing "+string(digit)] = func(r *identitybroker.RegisterAgentRequest) {
			r.Incarnation = r.Incarnation[:10] + string(digit) + r.Incarnation[11:]
		}
	}
	for name, mutate := range registers {
		req := registerRequest(s)
		mutate(&req)
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent with "+name, err, identitybroker.CodeInvalidArgument, "")
	}

	authorizes := map[string]func(*identitybroker.AuthorizeCallRequest){
		"no session":    func(r *identitybroker.AuthorizeCallRequest) { r.SessionID = "" },
		"no credential": func(r *identitybroker.AuthorizeCallRequest) { r.Credential = identitybroker.Token{} },
		"no operation":  func(r *identitybroker.AuthorizeCallRequest) { r.OperationID = "" },
		"no server":     func(r *identitybroker.AuthorizeCallRequest) { r.Server = "" },
		"no tool":       func(r *identitybroker.AuthorizeCallRequest) { r.Tool = "" },
		"no arguments hash": func(r *identitybroker.AuthorizeCallRequest) {
			r.ArgumentsSHA256 = ""
		},
		"a 63-character arguments hash": func(r *identitybroker.AuthorizeCallRequest) {
			r.ArgumentsSHA256 = r.ArgumentsSHA256[:63]
		},
		"an uppercase arguments hash": func(r *identitybroker.AuthorizeCallRequest) {
			r.ArgumentsSHA256 = strings.ToUpper(r.ArgumentsSHA256)
		},
		"a list naming a tool": func(r *identitybroker.AuthorizeCallRequest) {
			r.Method, r.ArgumentsSHA256, r.ToolCallID = identitybroker.MethodToolsList, "", ""
		},
		"a list carrying an arguments hash": func(r *identitybroker.AuthorizeCallRequest) {
			r.Method, r.Tool, r.ToolCallID = identitybroker.MethodToolsList, "", ""
		},
		"a list carrying a tool call ID": func(r *identitybroker.AuthorizeCallRequest) {
			r.Method, r.Tool, r.ArgumentsSHA256 = identitybroker.MethodToolsList, "", ""
		},
		"a tool call ID over 256 bytes": func(r *identitybroker.AuthorizeCallRequest) { r.ToolCallID = strings.Repeat("a", 257) },
		"a tool call ID with a space":   func(r *identitybroker.AuthorizeCallRequest) { r.ToolCallID = "call 1" },
		"no method":                     func(r *identitybroker.AuthorizeCallRequest) { r.Method = "" },
		"an unknown method":             func(r *identitybroker.AuthorizeCallRequest) { r.Method = "resources/read" },
		"no run":                        func(r *identitybroker.AuthorizeCallRequest) { r.RunID = "" },
		"no run owner":                  func(r *identitybroker.AuthorizeCallRequest) { r.RunOwner = identitybroker.Owner{} },
		"a bad run owner":               func(r *identitybroker.AuthorizeCallRequest) { r.RunOwner.Subject = "alice 204" },
		"a bad delegation":              func(r *identitybroker.AuthorizeCallRequest) { r.DelegationID = "D 1" },
		"a bad rejected attempt": func(r *identitybroker.AuthorizeCallRequest) {
			r.RejectedAttemptID = "att\x00"
		},
	}
	for name, mutate := range authorizes {
		req := authorizeRequest(s.ID)
		mutate(&req)
		_, err := svc.AuthorizeCall(ctx, req)
		wantError(t, "AuthorizeCall with "+name, err, identitybroker.CodeInvalidArgument, "")
	}
}
