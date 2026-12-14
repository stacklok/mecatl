package mcpbroker

import (
	"net/http"
	"slices"
	"testing"

	"github.com/stacklok/toolhive/pkg/authserver/storage"

	"github.com/stacklok/mecatl/identitybroker/testutil/identityharness"
)

// The tests in this file run AS-2 over a store that outlives it, as Redis
// does across restarts, and check the company identities it keeps there are
// bound to the IdP issuer and claim they were created under. None is
// parallel: the real AS-1's sign-ins select users at a shared IdP.

// serveGatewayOver is serveGateway trusting as1, with AS-2 keeping its users
// in store, which outlives the process.
func serveGatewayOver(t *testing.T, as1 trustedAS1, store *storage.MemoryStorage) *servedGateway {
	t.Helper()
	return serveGatewayWith(t, as1, true, func(c *ToolHiveConfig) { c.AuthStorage = &nonClosingMemoryStorage{MemoryStorage: store} })
}

// companyIdentity is the company identity store holds for user, failing when
// there is none.
func companyIdentity(t *testing.T, store *storage.MemoryStorage, user string) *storage.ProviderIdentity {
	t.Helper()
	identity, err := store.GetProviderIdentity(t.Context(), as2CompanyIdPUpstream, user)
	if err != nil {
		t.Fatalf("company identity of %s: %v", user, err)
	}
	return identity
}

// gatewaySubject is the sub of a gateway token.
func gatewaySubject(t *testing.T, token string) string {
	t.Helper()
	sub, err := unverifiedClaims(t, token).GetSubject()
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// TestAS2CompanyIdPChangeOverOneStoreGivesNewUsers runs AS-2 twice over one
// store: first with one company IdP, then with another whose users have the
// same sub values. Alice's ID-JAG from the second IdP's AS-1 does not
// resolve to the user she was at the first: AS-2 refuses it as
// subject_unknown, which the broker answers with the connect link
// (TestGatewayCallForAUserWhoNeverSignedInAtTheGateway). Signing in at the
// second IdP gives her a new user, whose call runs with the provider account
// she connects then.
func TestAS2CompanyIdPChangeOverOneStoreGivesNewUsers(t *testing.T) {
	store := storage.NewMemoryStorage()
	t.Cleanup(func() { _ = store.Close() })

	first := startTrustedAS1(t)
	g := serveGatewayOver(t, first, store)
	mustConnect(t, g, identityharness.Alice)
	before := companyIdentity(t, store, identityharness.Alice)
	if !before.MatchesBinding(first.a.Harness.IdP.Issuer(), "sub") {
		t.Fatalf("Alice's company identity %+v, want it bound to the first IdP's issuer and sub", before)
	}
	if err := g.process.Close(); err != nil {
		t.Fatalf("close the first AS-2: %v", err)
	}

	second := startTrustedAS1(t)
	if second.a.Harness.IdP.Issuer() == first.a.Harness.IdP.Issuer() {
		t.Fatal("both AS-1s use one company IdP issuer")
	}
	g = serveGatewayOver(t, second, store)
	as2 := g.process.AS2
	if status, body, _ := redeemEcho(t, second, g.broker, as2, second.alice, "op-before"); status != http.StatusBadRequest || refusalReason(body) != "subject_unknown" {
		t.Fatalf("Alice's redemption from the second IdP before she signs in there: status %d, body %v; want subject_unknown", status, body)
	}
	if got := companyIdentity(t, store, identityharness.Alice); got.UserID != before.UserID {
		t.Fatalf("a refused redemption changed Alice's company identity to user %q, want %q", got.UserID, before.UserID)
	}

	mustConnect(t, g, identityharness.Alice)
	after := companyIdentity(t, store, identityharness.Alice)
	if after.UserID == before.UserID || !after.MatchesBinding(second.a.Harness.IdP.Issuer(), "sub") {
		t.Fatalf("after Alice signed in at the second IdP, her company identity is %+v; want a new user bound to that IdP's issuer and sub, not %q", after, before.UserID)
	}
	if n := store.Stats().Users; n != 2 {
		t.Fatalf("AS-2 has %d users, want 2: Alice at each IdP", n)
	}
	connected := g.provider.LastIssued()
	if connected == "" {
		t.Fatal("Alice's sign-in at the second IdP did not reach the provider")
	}
	token := echoGatewayToken(t, second, g.broker, as2, second.alice, "op-after")
	if sub := gatewaySubject(t, token); sub != after.UserID {
		t.Fatalf("gateway token sub = %q, want Alice's new user %q", sub, after.UserID)
	}
	wantRan(t, "Alice's gateway call after she signed in at the second IdP", sendEcho(t, as2.Resource, g.server.Client(), token, "op-after"))
	if got := g.backend.calls(); !slices.Equal(got, []string{"Bearer " + connected}) {
		t.Fatalf("backend saw %v, want only the provider token Alice connected under her new user", got)
	}
}

// TestAS2KeepsACompanyIdentityStoredBeforeTheBinding: a company identity
// stored without an issuer or claim, as AS-2 stored them before ToolHive
// bound them, still resolves Alice's ID-JAG to her user, and her next
// sign-in keeps that user and binds the identity to the current IdP and
// claim.
func TestAS2KeepsACompanyIdentityStoredBeforeTheBinding(t *testing.T) {
	store := storage.NewMemoryStorage()
	t.Cleanup(func() { _ = store.Close() })
	const legacyUser = "legacy-alice"
	if err := store.CreateUser(t.Context(), &storage.User{ID: legacyUser}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProviderIdentity(t.Context(), &storage.ProviderIdentity{
		UserID: legacyUser, ProviderID: as2CompanyIdPUpstream, ProviderSubject: identityharness.Alice,
	}); err != nil {
		t.Fatal(err)
	}

	as1 := startTrustedAS1(t)
	g := serveGatewayOver(t, as1, store)
	as2 := g.process.AS2
	status, body, _ := redeemEcho(t, as1, g.broker, as2, as1.alice, "op-before")
	token, _ := body["access_token"].(string)
	if status != http.StatusOK || token == "" {
		t.Fatalf("Alice's redemption over her identity stored before the binding: status %d, body %v; want a gateway token", status, body)
	}
	if sub := gatewaySubject(t, token); sub != legacyUser {
		t.Fatalf("gateway token sub = %q, want her stored user %q", sub, legacyUser)
	}
	if !companyIdentity(t, store, identityharness.Alice).IsUnstamped() {
		t.Fatal("a redemption bound Alice's company identity; only a sign-in does")
	}

	mustConnect(t, g, identityharness.Alice)
	identity := companyIdentity(t, store, identityharness.Alice)
	if identity.UserID != legacyUser || !identity.MatchesBinding(as1.a.Harness.IdP.Issuer(), "sub") {
		t.Fatalf("after Alice signed in, her company identity is %+v; want user %q bound to the IdP's issuer and sub", identity, legacyUser)
	}
	if n := store.Stats().Users; n != 1 {
		t.Fatalf("AS-2 has %d users, want only Alice's stored one", n)
	}
	token = echoGatewayToken(t, as1, g.broker, as2, as1.alice, "op-after")
	if sub := gatewaySubject(t, token); sub != legacyUser {
		t.Fatalf("gateway token sub after sign-in = %q, want %q", sub, legacyUser)
	}
	wantRan(t, "Alice's gateway call after she signed in", sendEcho(t, as2.Resource, g.server.Client(), token, "op-after"))
}
