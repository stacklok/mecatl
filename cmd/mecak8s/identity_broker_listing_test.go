package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

// workspaceEnrollment is the API's workspace enrollment projection.
type workspaceEnrollment struct {
	ID              string `json:"enrollment_id"`
	Status          string `json:"status"`
	PresentationURL string `json:"presentation_url"`
}

// enroll posts path under Alice's session id's workspace enrollment and
// returns the projection.
func enroll(t *testing.T, g *connectGateway, id, path string) workspaceEnrollment {
	t.Helper()
	status, body := apiCall(t, http.MethodPost, g.api+"/v1/sessions/"+id+"/workspace-enrollment/"+path, g.alice, "")
	var got workspaceEnrollment
	if status != http.StatusOK || json.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("workspace enrollment %s: status %d: %s", path, status, body)
	}
	return got
}

// TestIdentityBrokerListsGatewayToolsWithOneSignIn runs #2729 through
// mecak8s's startup, with the real AS-1, AS-2, and vMCP: Alice, signed in
// at AS-1 but never at the gateway, connects her session's workspace
// services. The listing is refused at AS-2 (subject_unknown), so the
// enrollment stays pending and presents the connect link, not an OAuth
// sign-in. She opens the link, and connecting again lists the calendar's
// tools with the identity broker's token, with no further sign-in.
//
// It is not parallel: the protected route's client secret is read from an
// environment variable.
func TestIdentityBrokerListsGatewayToolsWithOneSignIn(t *testing.T) {
	g := serveConnectGateway(t, connectCallScript)
	id := g.createSession(t, g.alice)

	pending := enroll(t, g, id, "connect")
	link := g.host.URL + "/v1/mcp/broker/connect"
	if pending.Status != "pending" || pending.PresentationURL != link {
		t.Fatalf("connect before Alice signed in at the gateway = %+v, want pending with the connect link %s", pending, link)
	}

	// Connecting again keeps the one enrollment and presents the link again,
	// so a client that lost the first answer can still open it.
	if again := enroll(t, g, id, "connect"); again.ID != pending.ID || again.Status != "pending" || again.PresentationURL != link {
		t.Fatalf("connect again = %+v, want enrollment %s pending with the connect link", again, pending.ID)
	}

	status, page, _ := g.open(t, link, identityharness.Alice)
	wantRetryPage(t, status, page)

	// A new enrollment lists at once; the old one waits out its interval.
	connected := enroll(t, g, id, pending.ID+"/retry")
	if connected.Status != "connected" || connected.PresentationURL != "" {
		t.Fatalf("connect after Alice signed in at the gateway = %+v, want connected with nothing to present", connected)
	}
	owner := session.WithPrincipal(t.Context(), &session.Principal{Issuer: g.h.IdP.Issuer(), Subject: identityharness.Alice, GrantType: session.GrantTypeUser})
	sess, err := g.built.Service.GetSession(owner, session.SessionID(id))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	authority, bound := sess.BoundAuthority()
	if !bound || !slices.Contains(authority.CapabilitySet.Tools, "mcp__calendar__echo") {
		t.Fatalf("the session's tools = %v (bound %t), want the calendar's listed echo", authority.CapabilitySet.Tools, bound)
	}
}
