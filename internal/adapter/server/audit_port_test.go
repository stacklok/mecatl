package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// countingAuditor counts what it is asked to record.
type countingAuditor struct {
	mu                          sync.Mutex
	ownership, deleted, request int
}

func (a *countingAuditor) SessionOwnership(context.Context, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ownership++
}

func (a *countingAuditor) SessionDeleted(context.Context, server.SessionDeletion) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deleted++
}

func (a *countingAuditor) APIRequest(server.AuditRequest) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.request++
	return "rec_counted"
}

// TestNoSessionAuditorIsAuditingOff pins that a nil Config.Audit, as the
// composition root leaves it when the identity broker is off, means auditing is
// off: an owned read and an owner delete neither panic nor record.
func TestNoSessionAuditorIsAuditingOff(t *testing.T) {
	svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
		cfg.OwnershipEnforced = true
	})
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSession(ctx, sess.ID); err != nil {
		t.Fatalf("owned read: %v", err)
	}
	if err := svc.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatalf("owner delete: %v", err)
	}
}

// TestSessionAuditorIsCalledWhenSet is the control of the test above: a
// real auditor is called for the same read and delete.
func TestSessionAuditorIsCalledWhenSet(t *testing.T) {
	a := &countingAuditor{}
	svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
		cfg.OwnershipEnforced = true
		cfg.Audit = a
	})
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ownership == 0 || a.deleted != 1 {
		t.Fatalf("auditor saw %d ownership checks and %d deletions, want some and 1", a.ownership, a.deleted)
	}
}

// admittedHTTPAuditID serves one admitted HTTP request through auth and returns
// the audit ID on the handler's context.
func admittedHTTPAuditID(t *testing.T, auth *server.Authenticator) string {
	t.Helper()
	var seen string
	h := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = server.AuditRequestID(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer static")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("HTTP status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	return seen
}

// admittedGRPCAuditID serves one admitted unary call through auth and returns
// the audit ID on the handler's context.
func admittedGRPCAuditID(t *testing.T, auth *server.Authenticator) string {
	t.Helper()
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "Bearer static"))
	var seen string
	_, err := auth.UnaryInterceptor()(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/mecatl.v1.HarnessService/GetSession"},
		func(ctx context.Context, _ any) (any, error) {
			seen = server.AuditRequestID(ctx)
			return nil, nil
		})
	if err != nil {
		t.Fatalf("admitted gRPC call: %v", err)
	}
	return seen
}

// TestNoRequestAuditorIsAuditingOff pins that the edge with no
// SecurityConfig.Audit admits requests, with no request ID on the handler's
// context.
func TestNoRequestAuditorIsAuditingOff(t *testing.T) {
	auth := server.NewAuthenticator(server.SecurityConfig{AuthToken: "static"})
	if id := admittedHTTPAuditID(t, auth); id != "" {
		t.Fatalf("HTTP handler saw audit ID %q, want none", id)
	}
	if id := admittedGRPCAuditID(t, auth); id != "" {
		t.Fatalf("gRPC handler saw audit ID %q, want none", id)
	}
}

// TestRequestAuditorIsCalledOncePerRequest pins that each request the edge
// admits makes one APIRequest call, and the ID it returns is readable through
// AuditRequestID.
func TestRequestAuditorIsCalledOncePerRequest(t *testing.T) {
	a := &countingAuditor{}
	auth := server.NewAuthenticator(server.SecurityConfig{AuthToken: "static", Audit: a})
	if id := admittedHTTPAuditID(t, auth); id != "rec_counted" {
		t.Fatalf("HTTP handler saw audit ID %q, want rec_counted", id)
	}
	if id := admittedGRPCAuditID(t, auth); id != "rec_counted" {
		t.Fatalf("gRPC handler saw audit ID %q, want rec_counted", id)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.request != 2 {
		t.Fatalf("APIRequest called %d times for 2 requests", a.request)
	}
}

// TestStreamInterceptorCarriesTheAuditID pins the stream path of the request
// auditor: with an auditor the handler's stream context carries the ID the
// auditor returned, and with none it carries no ID.
func TestStreamInterceptorCarriesTheAuditID(t *testing.T) {
	a := &countingAuditor{}
	audited := server.NewAuthenticator(server.SecurityConfig{AuthToken: "static", Audit: a})
	ctx, err := callStream(audited, "static")
	if err != nil {
		t.Fatalf("audited stream: %v", err)
	}
	if id := server.AuditRequestID(ctx); id != "rec_counted" {
		t.Fatalf("audited stream saw audit ID %q, want rec_counted", id)
	}
	unaudited := server.NewAuthenticator(server.SecurityConfig{AuthToken: "static"})
	ctx, err = callStream(unaudited, "static")
	if err != nil {
		t.Fatalf("unaudited stream: %v", err)
	}
	if id := server.AuditRequestID(ctx); id != "" {
		t.Fatalf("unaudited stream saw audit ID %q, want none", id)
	}
}
