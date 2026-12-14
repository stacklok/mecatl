package server

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

// panicAuditor panics when called, so a call the server should not make fails
// the test loudly.
type panicAuditor struct{ called *bool }

func (a panicAuditor) SessionOwnership(context.Context, string, bool) {
	*a.called = true
	panic("auditor called")
}

func (a panicAuditor) SessionDeleted(context.Context, SessionDeletion) {
	*a.called = true
	panic("auditor called")
}

// TestAuthorizeSessionWithoutAnAuditor pins that a Service built without
// NewService, as white-box tests do, has a nil Config.Audit and still
// authorizes: owned and foreign sessions are told apart, and nothing panics.
func TestAuthorizeSessionWithoutAnAuditor(t *testing.T) {
	alice := &session.Principal{Issuer: "https://idp.example.com", Subject: "alice", GrantType: session.GrantTypeUser}
	bob := &session.Principal{Issuer: "https://idp.example.com", Subject: "bob", GrantType: session.GrantTypeUser}
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	owned := session.New("owned", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
	owned.Owner = alice

	svc := &Service{cfg: Config{OwnershipEnforced: true}}
	ctx := session.WithPrincipal(t.Context(), alice)
	if err := svc.authorizeSession(ctx, owned); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if err := svc.authorizeSession(session.WithPrincipal(t.Context(), bob), owned); err == nil {
		t.Fatal("foreign caller was authorized")
	}
}

// TestNilAuditorHelper pins the one nil rule: a nil interface and a nil pointer
// in an interface are both no auditor, and a real one is kept.
func TestNilAuditorHelper(t *testing.T) {
	var called bool
	var typedNil *struct{ SessionAuditor }
	for name, in := range map[string]SessionAuditor{
		"nil interface": nil,
		"typed nil":     nilPtrAuditor(typedNil),
	} {
		if got := nilAuditor(in); got != nil {
			t.Fatalf("%s: got %v, want nil", name, got)
		}
	}
	live := panicAuditor{called: &called}
	if got := nilAuditor[SessionAuditor](live); got == nil {
		t.Fatal("a real auditor was dropped")
	}
	if called {
		t.Fatal("normalizing called the auditor")
	}
}

// nilPtrAuditor returns p as a SessionAuditor (a non-nil interface holding a
// nil pointer).
func nilPtrAuditor(p *struct{ SessionAuditor }) SessionAuditor { return p }
