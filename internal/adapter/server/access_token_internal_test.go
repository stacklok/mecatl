package server

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

const internalBearer = "as1-internal-bearer-c41d"

var internalToken = identitybroker.NewToken(internalBearer)

func TestRequestAccessTokenEndsWithTheRequest(t *testing.T) {
	ctx, done := withRequestAccessToken(t.Context(), internalToken)
	detached := context.WithoutCancel(ctx)
	for name, c := range map[string]context.Context{"request": ctx, "detached copy": detached} {
		if got := accessTokenFromRequest(c).Value(); got != internalBearer {
			t.Fatalf("%s token during the request = %q, want the bearer", name, got)
		}
	}
	done()
	for name, c := range map[string]context.Context{"request": ctx, "detached copy": detached} {
		if !accessTokenFromRequest(c).IsZero() {
			t.Fatalf("%s still yields the token after the request returned", name)
		}
	}
	if !accessTokenFromRequest(t.Context()).IsZero() {
		t.Fatal("a context with no request yields a token")
	}
}

// TestServerOwnedContextsHaveNoAccessToken pins that work the server owns
// after a request neither holds the request's access token nor records its
// ownership checks against the request's audit record.
func TestServerOwnedContextsHaveNoAccessToken(t *testing.T) {
	ctx, done := withRequestAccessToken(apiaudit.WithRequest(t.Context(), "req-1"), internalToken)
	defer done()

	if plain := t.Context(); detachFromRequest(plain) != plain {
		t.Fatal("stripping a context with no token changed it")
	}
	if d := detachFromRequest(ctx); !accessTokenFromRequest(d).IsZero() || apiaudit.RequestRecord(d) != "" {
		t.Fatal("detachFromRequest kept the token or the request's audit record")
	}

	detached, cancel := (&Service{}).detachedControlContext(ctx)
	defer cancel()
	if !accessTokenFromRequest(detached).IsZero() || apiaudit.RequestRecord(detached) != "" {
		t.Fatal("detachedControlContext kept the request's token or audit record")
	}

	st := &runState{}
	st.recordExactApprovalContext(ctx, "ask-1")
	if approval := st.exactApprovalContexts["ask-1"]; !accessTokenFromRequest(approval).IsZero() || apiaudit.RequestRecord(approval) != "" {
		t.Fatal("recordExactApprovalContext kept the request's token or audit record")
	}

	// The request itself still has its token.
	if accessTokenFromRequest(ctx).Value() != internalBearer || apiaudit.RequestRecord(ctx) != "req-1" {
		t.Fatal("stripping a derived context removed the request's token or audit record")
	}
}

func TestWithVerifiedCallerCarriesATokenOnlyWithAPrincipal(t *testing.T) {
	alice := &session.Principal{Issuer: "https://login.example.com", Subject: "alice", GrantType: session.GrantTypeUser}
	ctx, done := withVerifiedCaller(t.Context(), alice, internalToken)
	if p := session.PrincipalFromContext(ctx); p == nil || p.Subject != alice.Subject || accessTokenFromRequest(ctx).Value() != internalBearer {
		t.Fatal("a verified caller lacks its principal or token")
	}
	done()
	if !accessTokenFromRequest(ctx).IsZero() {
		t.Fatal("done left the token")
	}

	ctx, done = withVerifiedCaller(t.Context(), nil, internalToken)
	defer done()
	if !accessTokenFromRequest(ctx).IsZero() {
		t.Fatal("a request without a verified principal carries a token")
	}
}
