package conformance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

func mustRegister(t *testing.T, svc identitybroker.Service, req identitybroker.RegisterAgentRequest) identitybroker.Registration {
	t.Helper()
	return mustRegisterAt(t, svc, req, time.Now)
}

// mustRegisterAt is mustRegister for an implementation reading the time from
// now.
func mustRegisterAt(t *testing.T, svc identitybroker.Service, req identitybroker.RegisterAgentRequest, now func() time.Time) identitybroker.Registration {
	t.Helper()
	reg, err := svc.RegisterAgent(context.Background(), req)
	if err != nil {
		t.Fatalf("RegisterAgent(%s): %v", req.Incarnation, err)
	}
	if err := identitybroker.CheckRegistration(reg); err != nil {
		t.Fatalf("RegisterAgent(%s) returned agent %+v: %v", req.Incarnation, reg.Agent, err)
	}
	if reg.Credential.IsZero() {
		t.Fatal("RegisterAgent returned no credential")
	}
	if !reg.ExpiresAt.After(now()) {
		t.Fatalf("RegisterAgent returned a credential expiring at %v, want a future time", reg.ExpiresAt)
	}
	return reg
}

func runAgents(t *testing.T, factory serviceFactory) {
	ctx := context.Background()

	t.Run("a main agent registers and gets a credential", func(t *testing.T) {
		svc := factory(t)
		mustRegister(t, svc, registerRequest(mustOpen(t, svc, openRequest("hostS42", alice))))
	})

	t.Run("a main agent registers with a loaded global definition", func(t *testing.T) {
		svc := factory(t)
		req := registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))
		req.Definition = ReviewerDefinition
		mustRegister(t, svc, req)
	})

	t.Run("a definition the broker did not load is refused", func(t *testing.T) {
		for name, def := range map[string]identitybroker.DefinitionRef{
			"named only by name":   {Name: MainDefinition.Name},
			"an unknown name":      {Source: identitybroker.SourceGlobal, Name: "planner", Revision: "r1"},
			"another revision":     {Source: ReviewerDefinition.Source, Name: ReviewerDefinition.Name, Revision: "r2"},
			"another source":       {Source: identitybroker.SourceGlobal, Name: MainDefinition.Name, Revision: MainDefinition.Revision},
			"a missing revision":   {Source: MainDefinition.Source, Name: MainDefinition.Name},
			"a built-in elsewhere": {Source: identitybroker.SourceSystem, Name: ReviewerDefinition.Name, Revision: ReviewerDefinition.Revision},
		} {
			t.Run(name, func(t *testing.T) {
				svc := factory(t)
				s := mustOpen(t, svc, openRequest("hostS42", alice))
				req := registerRequest(s)
				req.Definition = def
				_, err := svc.RegisterAgent(ctx, req)
				wantError(t, "RegisterAgent with a definition the broker did not load", err, identitybroker.CodePermissionDenied, "")
				// Nothing was recorded: the agent registers with a loaded one.
				mustRegister(t, svc, registerRequest(s))
			})
		}
	})

	t.Run("an agent's SPIFFE ID carries no definition, session, or incarnation", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		reg := mustRegister(t, svc, registerRequest(s))
		for _, part := range []string{s.Incarnation, s.HostSessionID, s.ID, MainDefinition.Name, MainDefinition.Source, alice.Subject} {
			if strings.Contains(reg.Agent.Subject, part) {
				t.Fatalf("agent SPIFFE ID %q contains %q", reg.Agent.Subject, part)
			}
		}
	})

	t.Run("a legacy incarnation registers", func(t *testing.T) {
		svc := factory(t)
		open := openRequest("hostS42", alice)
		open.Incarnation = "legacy_" + strings.Repeat("0f", 32)
		mustRegister(t, svc, registerRequest(mustOpen(t, svc, open)))
	})

	t.Run("registering again with another definition is refused", func(t *testing.T) {
		svc := factory(t)
		req := registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))
		first := mustRegister(t, svc, req)
		for name, def := range map[string]identitybroker.DefinitionRef{
			"another loaded definition": ReviewerDefinition,
			"another revision":          {Source: MainDefinition.Source, Name: MainDefinition.Name, Revision: "v2"},
		} {
			changed := req
			changed.Definition = def
			_, err := svc.RegisterAgent(ctx, changed)
			wantError(t, "RegisterAgent again with "+name, err, identitybroker.CodeAlreadyExists, "")
		}
		if again := mustRegister(t, svc, req); again.Agent != first.Agent {
			t.Fatalf("after refused changes, the agent is %+v, want %+v", again.Agent, first.Agent)
		}
	})

	t.Run("registering again returns the same agent with a credential", func(t *testing.T) {
		svc := factory(t)
		req := registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))
		first := mustRegister(t, svc, req)
		again := mustRegister(t, svc, req)
		if again.Agent != first.Agent {
			t.Fatalf("registering again returned agent %+v, want %+v", again.Agent, first.Agent)
		}
		if again.ExpiresAt.Before(first.ExpiresAt) {
			t.Fatalf("registering again returned a credential expiring at %v, before the first's %v", again.ExpiresAt, first.ExpiresAt)
		}
	})

	t.Run("agents with different incarnations are different agents", func(t *testing.T) {
		svc := factory(t)
		a := registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))
		b := registerRequest(mustOpen(t, svc, openRequest("hostS43", alice)))
		if ra, rb := mustRegister(t, svc, a), mustRegister(t, svc, b); ra.Agent == rb.Agent {
			t.Fatalf("two incarnations share agent %+v", ra.Agent)
		}
	})

	t.Run("a reopened session registers the agent again with the same identity", func(t *testing.T) {
		svc := factory(t)
		old := mustOpen(t, svc, openRequest("hostS42", alice))
		first := mustRegister(t, svc, registerRequest(old))
		mustClose(t, svc, old.ID)
		reopened := mustOpen(t, svc, openRequest("hostS42", alice))
		if again := mustRegister(t, svc, registerRequest(reopened)); again.Agent != first.Agent {
			t.Fatalf("after reopening, the agent is %+v, want %+v", again.Agent, first.Agent)
		}
	})

	t.Run("a main agent outside the root host session is refused", func(t *testing.T) {
		svc := factory(t)
		req := registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))
		req.HostSessionID = "hostS99"
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent of a main agent in another host session", err, identitybroker.CodePermissionDenied, "")
	})

	t.Run("a main agent with a stale incarnation is refused", func(t *testing.T) {
		svc := factory(t)
		// The host session was recreated under the same ID: the earlier
		// session's main agent has another incarnation.
		earlier := mustOpen(t, svc, openRequest("hostS42", alice))
		stale := mustRegister(t, svc, registerRequest(earlier))
		mustClose(t, svc, earlier.ID)
		recreated := openRequest("hostS42", alice)
		recreated.Incarnation = incarnation("hostS42 recreated")
		s := mustOpen(t, svc, recreated)
		req := registerRequest(s)
		req.Incarnation = earlier.Incarnation
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent of a main agent with a stale incarnation", err, identitybroker.CodePermissionDenied, "")
		// The recreated session's own main agent is a different agent.
		if got := mustRegister(t, svc, registerRequest(s)); got.Agent == stale.Agent {
			t.Fatalf("the recreated session's main agent is the stale one, %+v", got.Agent)
		}
	})

	t.Run("a child registers under a parent registered to the session", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		parent := mustRegister(t, svc, registerRequest(s))
		if got := mustRegister(t, svc, childRequest(s, parent.Agent, "child")); got.Agent == parent.Agent {
			t.Fatalf("the child shares its parent's agent %+v", got.Agent)
		}
	})

	t.Run("a child must report its parent's host session", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		parent := mustRegister(t, svc, registerRequest(s))
		sibling := mustRegister(t, svc, childRequest(s, parent.Agent, "sibling"))
		for name, host := range map[string]string{
			"another host session": "hostS43",
			"the child's own":      "hostS42-child",
			"a sibling's":          "hostS42-sibling",
		} {
			child := childRequest(s, parent.Agent, "child")
			child.ParentHostSessionID = host
			_, err := svc.RegisterAgent(ctx, child)
			wantError(t, "RegisterAgent of a child reporting "+name+" as its parent's host session", err, identitybroker.CodePermissionDenied, "")
		}
		// A grandchild reports its own parent's host session, not the root's.
		grandchild := childRequest(s, sibling.Agent, "grandchild")
		_, err := svc.RegisterAgent(ctx, grandchild)
		wantError(t, "RegisterAgent of a grandchild reporting the root host session", err, identitybroker.CodePermissionDenied, "")
		grandchild.ParentHostSessionID = "hostS42-sibling"
		mustRegister(t, svc, grandchild)
		// Positive control: the child registers with its parent's host session.
		mustRegister(t, svc, childRequest(s, parent.Agent, "child"))
	})

	t.Run("a child moves to a reopened session after its parent, keeping its identity", func(t *testing.T) {
		svc := factory(t)
		first := mustOpen(t, svc, openRequest("hostS42", alice))
		parent := mustRegister(t, svc, registerRequest(first))
		child := mustRegister(t, svc, childRequest(first, parent.Agent, "child"))
		mustClose(t, svc, first.ID)
		second := mustOpen(t, svc, openRequest("hostS42", alice))
		_, err := svc.RegisterAgent(ctx, childRequest(second, parent.Agent, "child"))
		wantError(t, "RegisterAgent of a child before its parent moved", err, identitybroker.CodePermissionDenied, "")
		if again := mustRegister(t, svc, registerRequest(second)); again.Agent != parent.Agent {
			t.Fatalf("the parent moved as %+v, want %+v", again.Agent, parent.Agent)
		}
		if again := mustRegister(t, svc, childRequest(second, parent.Agent, "child")); again.Agent != child.Agent {
			t.Fatalf("the child moved as %+v, want %+v", again.Agent, child.Agent)
		}
	})

	t.Run("a parent not registered to the session is refused", func(t *testing.T) {
		svc := factory(t)
		other := mustOpen(t, svc, openRequest("hostS43", alice))
		parentElsewhere := mustRegister(t, svc, registerRequest(other))
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		for name, parent := range map[string]identitybroker.AgentRef{
			"unregistered":           {Subject: parentElsewhere.Agent.Subject[:strings.LastIndex(parentElsewhere.Agent.Subject, "/")+1] + "ag_aaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"in another session":     parentElsewhere.Agent,
			"not a registered agent": {Subject: "spiffe://agents.example.com/other"},
		} {
			_, err := svc.RegisterAgent(ctx, childRequest(s, parent, "child"))
			wantError(t, "RegisterAgent under a parent "+name, err, identitybroker.CodePermissionDenied, "")
		}
	})

	t.Run("a registered agent cannot be taken over by another owner or host session", func(t *testing.T) {
		svc := factory(t)
		alices := mustOpen(t, svc, openRequest("hostS42", alice))
		first := mustRegister(t, svc, registerRequest(alices))
		// Sessions reporting the first agent's incarnation as their own, so
		// only the earlier registration can refuse them.
		withFirstIncarnation := func(host string, owner identitybroker.Owner) identitybroker.Session {
			req := openRequest(host, owner)
			req.Incarnation = alices.Incarnation
			return mustOpen(t, svc, req)
		}
		for name, s := range map[string]identitybroker.Session{
			"another owner's session":        withFirstIncarnation("hostS43", bob),
			"the owner's other host session": withFirstIncarnation("hostS44", alice),
		} {
			_, err := svc.RegisterAgent(ctx, registerRequest(s))
			wantError(t, "RegisterAgent of an existing agent from "+name, err, identitybroker.CodeAlreadyExists, "")
		}
		// The agent is unchanged: registering it again where it is succeeds.
		if again := mustRegister(t, svc, registerRequest(mustOpen(t, svc, openRequest("hostS42", alice)))); again.Agent != first.Agent {
			t.Fatalf("after refused takeovers, the agent is %+v, want %+v", again.Agent, first.Agent)
		}
	})

	t.Run("another owner reopening the host session cannot take over its agent", func(t *testing.T) {
		svc := factory(t)
		alices := mustOpen(t, svc, openRequest("hostS42", alice))
		mustRegister(t, svc, registerRequest(alices))
		mustClose(t, svc, alices.ID)
		// Only the owner differs from the earlier registration.
		_, err := svc.RegisterAgent(ctx, registerRequest(mustOpen(t, svc, openRequest("hostS42", bob))))
		wantError(t, "RegisterAgent of an existing agent by another owner", err, identitybroker.CodeAlreadyExists, "")
	})

	t.Run("a stand-in parent must be the root instance", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		main := mustRegister(t, svc, registerRequest(s)).Agent
		member := childRequest(s, main, "member")
		member.StandInParent = true
		mustRegister(t, svc, member)
		// A child of a child cannot have a stand-in parent: only the root
		// instance stands in for the API request.
		nested := childRequest(s, mustRegister(t, svc, childRequest(s, main, "reviewer")).Agent, "nested")
		nested.ParentHostSessionID = s.HostSessionID + "-reviewer"
		nested.StandInParent = true
		_, err := svc.RegisterAgent(ctx, nested)
		wantError(t, "RegisterAgent with a stand-in parent that is not the root", err, identitybroker.CodePermissionDenied, "")
		// Only the mark was refused: without it, the same child registers.
		nested.StandInParent = false
		mustRegister(t, svc, nested)
	})

	t.Run("check 7: a registered child cannot change its stand-in parent mark", func(t *testing.T) {
		for _, first := range []bool{false, true} {
			svc := factory(t)
			s := mustOpen(t, svc, openRequest("hostS42", alice))
			main := mustRegister(t, svc, registerRequest(s)).Agent
			req := childRequest(s, main, "member")
			req.StandInParent = first
			mustRegister(t, svc, req)
			mustRegister(t, svc, req)
			req.StandInParent = !first
			_, err := svc.RegisterAgent(ctx, req)
			wantError(t, "RegisterAgent changing the stand-in parent mark", err, identitybroker.CodeAlreadyExists, "")
		}
	})

	t.Run("check 7: a reopened session keeps the stand-in parent mark", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		req := childRequest(s, mustRegister(t, svc, registerRequest(s)).Agent, "member")
		req.StandInParent = true
		mustRegister(t, svc, req)
		mustClose(t, svc, s.ID)
		reopened := mustOpen(t, svc, openRequest("hostS42", alice))
		again := childRequest(reopened, mustRegister(t, svc, registerRequest(reopened)).Agent, "member")
		again.StandInParent = false
		_, err := svc.RegisterAgent(ctx, again)
		wantError(t, "RegisterAgent dropping the stand-in parent mark in a reopened session", err, identitybroker.CodeAlreadyExists, "")
		again.StandInParent = true
		mustRegister(t, svc, again)
	})

	t.Run("a stand-in parent mark needs a parent", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		req := registerRequest(s)
		req.StandInParent = true
		_, err := svc.RegisterAgent(ctx, req)
		wantError(t, "RegisterAgent of a main agent with a stand-in parent mark", err, identitybroker.CodeInvalidArgument, "")
	})

	t.Run("a registered child cannot change its parent", func(t *testing.T) {
		svc := factory(t)
		s := mustOpen(t, svc, openRequest("hostS42", alice))
		parent := mustRegister(t, svc, registerRequest(s))
		childReq := childRequest(s, parent.Agent, "child")
		child := mustRegister(t, svc, childReq)
		siblingReq := childRequest(s, parent.Agent, "sibling")
		sibling := mustRegister(t, svc, siblingReq)
		for name, newParent := range map[string]struct {
			agent identitybroker.AgentRef
			host  string
		}{
			"itself":    {child.Agent, childReq.HostSessionID},
			"a sibling": {sibling.Agent, siblingReq.HostSessionID},
		} {
			// The reported parent host session matches the new parent, so
			// only the earlier registration can refuse the change.
			req := childReq
			req.Parent = newParent.agent
			req.ParentHostSessionID = newParent.host
			_, err := svc.RegisterAgent(ctx, req)
			wantError(t, "RegisterAgent of a child with "+name+" as parent", err, identitybroker.CodeAlreadyExists, "")
		}
	})
}
