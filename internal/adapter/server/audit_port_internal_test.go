package server

import (
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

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
