package serverintegration

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/serverkit/server"
	"github.com/stacklok/mecatl/serverkit/server/servertest"
)

// TestListSessionsCarriesTitle asserts the ListSessions wire (gRPC + HTTP) carries
// the derived Title on the SessionSummary row.
func TestListSessionsCarriesTitle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := jsonlstore.New(dir)
	if err != nil {
		t.Fatalf("jsonlstore: %v", err)
	}
	// The loop seeds the snapshot Title from the first genuine prompt (via
	// SetTitle); the fast MetaList path returns the snapshot Title ONLY (the
	// lazy deriveTitle walk needs the full conversation, which MetaList skips).
	// So seed the Title here to mirror production — this test asserts the Title
	// CARRIES on the wire, not the lazy fallback (tested separately via
	// TestDeriveTitle* / TestGetSessionCarriesTitle/lazy).
	s := saveSessionWithPrompt(ctx, t, st, "ls-title", "List my sessions please", true)
	setSessionMtime(t, dir, s.ID, time.Unix(1800000000, 0).UTC())
	svc := titleService(t, st)

	t.Run("gRPC", func(t *testing.T) {
		client, cleanup := servertest.DialGRPC(t, svc)
		defer cleanup()
		resp, err := client.ListSessions(ctx, &mecatlv1.ListSessionsRequest{})
		if err != nil {
			t.Fatalf("ListSessions: %v", err)
		}
		if len(resp.GetSessions()) != 1 {
			t.Fatalf("sessions = %d, want 1", len(resp.GetSessions()))
		}
		row := resp.GetSessions()[0]
		if row.GetTitleMetadata().GetTitle() != "List my sessions please" {
			t.Errorf("gRPC row Title = %q, want %q", row.GetTitleMetadata().GetTitle(), "List my sessions please")
		}
	})
	t.Run("HTTP", func(t *testing.T) {
		srv := httptest.NewServer(server.NewHTTPHandler(svc))
		defer srv.Close()
		var resp mecatlv1.ListSessionsResponse
		if code := httpGet(t, srv, "/v1/sessions", &resp); code != 200 {
			t.Fatalf("GET /v1/sessions status = %d", code)
		}
		if len(resp.GetSessions()) != 1 {
			t.Fatalf("sessions = %d, want 1", len(resp.GetSessions()))
		}
		if got := resp.GetSessions()[0].GetTitleMetadata().GetTitle(); got != "List my sessions please" {
			t.Errorf("HTTP row Title = %q, want %q", got, "List my sessions please")
		}
	})
}
