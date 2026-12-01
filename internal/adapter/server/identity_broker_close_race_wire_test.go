package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestIdentityBrokerCloseAfterAConvertingOpenOnTheWire drives, through the
// real authenticator and handlers, a run entry whose broker session closes
// between the open that converted the request's token and the agent's
// registration (credentials-and-lifecycle.md step (3)). The gRPC Converse
// stream, which mecatui enters runs with, and the HTTP prompt both answer it
// as an open refused with session_closed: identity_broker_unavailable (503)
// while the session remains and session_not_found (404) once it is gone.
// Neither is the bearer_rejected 401 (on gRPC, Unauthenticated with that
// reason), and the HTTP answer carries no WWW-Authenticate challenge, so a
// client does not treat the spent token as a rejected credential.
func TestIdentityBrokerCloseAfterAConvertingOpenOnTheWire(t *testing.T) {
	for _, tt := range []struct {
		name     string
		closeAs  closeKind
		grpcCode codes.Code
		http     int
		reason   string
	}{
		{name: "the session remains", closeAs: closeKept, grpcCode: codes.Unavailable, http: http.StatusServiceUnavailable, reason: "identity_broker_unavailable"},
		{name: "the session was deleted", closeAs: closeDeleted, grpcCode: codes.NotFound, http: http.StatusNotFound, reason: "session_not_found"},
	} {
		t.Run(tt.name+"/grpc converse", func(t *testing.T) {
			f, sess := newCloseAfterConvertFixture(t, tt.closeAs)
			client, cleanup := dialGRPCSecure(t, f.svc, f.auth)
			t.Cleanup(cleanup)
			ctx, cancel := context.WithTimeout(bearerCtx(t.Context(), f.token()), 10*time.Second)
			defer cancel()
			stream, err := client.Converse(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := stream.Send(&mecatlv1.ConverseRequest{
				Kind: &mecatlv1.ConverseRequest_Prompt{Prompt: &mecatlv1.Prompt{SessionId: string(sess.ID), Text: "go"}},
			}); err != nil {
				t.Fatal(err)
			}
			_, err = stream.Recv()
			st, ok := status.FromError(err)
			if !ok || st.Code() != tt.grpcCode || errorCodeOf(t, st) != tt.reason {
				t.Fatalf("Converse = %v; want %v with reason %q", err, tt.grpcCode, tt.reason)
			}
			f.wantRefusedBeforeTheAgent(t)
		})
		t.Run(tt.name+"/http prompt", func(t *testing.T) {
			f, sess := newCloseAfterConvertFixture(t, tt.closeAs)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+string(sess.ID)+"/prompt", strings.NewReader(`{"text":"go"}`))
			req.Header.Set("Authorization", "Bearer "+f.token())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			rec := httptest.NewRecorder()
			f.auth.Middleware(server.NewHTTPHandler(f.svc)).ServeHTTP(rec, req)
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("problem body %q: %v", rec.Body.String(), err)
			}
			if rec.Code != tt.http || body.Code != tt.reason {
				t.Fatalf("prompt = %d %q; want %d %q", rec.Code, body.Code, tt.http, tt.reason)
			}
			if challenge := rec.Header().Values("WWW-Authenticate"); len(challenge) != 0 {
				t.Fatalf("prompt carried a bearer challenge %q", challenge)
			}
			f.wantRefusedBeforeTheAgent(t)
		})
	}
}
