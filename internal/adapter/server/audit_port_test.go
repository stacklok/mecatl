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

// derefAuditor is a host auditor whose methods dereference their receiver, so
// calling one through a nil pointer panics: the opposite of the recorder, which
// tolerates a nil receiver.
type derefAuditor struct{ calls int }

func (a *derefAuditor) SessionOwnership(context.Context, string, bool)         { a.calls++ }
func (a *derefAuditor) SessionDeleted(context.Context, server.SessionDeletion) { a.calls++ }
func (a *derefAuditor) APIRequest(server.AuditRequest) string {
	a.calls++
	return "rec_deref"
}

var (
	_ server.SessionAuditor = (*derefAuditor)(nil)
	_ server.RequestAuditor = (*derefAuditor)(nil)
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

// TestTypedNilSessionAuditorIsAuditingOff pins that a nil pointer stored in
// Config.Audit, as the composition root does when the identity broker is off,
// means auditing is off: NewService turns it into no auditor, so an owned read
// and an owner delete neither panic nor call it.
func TestTypedNilSessionAuditorIsAuditingOff(t *testing.T) {
	var typedNil *derefAuditor
	svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
		cfg.OwnershipEnforced = true
		cfg.Audit = typedNil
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

// TestSessionAuditorIsCalledWhenSet is the control of the typed-nil test: a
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

// TestTypedNilRequestAuditorIsAuditingOff pins that the edge treats a nil
// pointer in SecurityConfig.Audit as auditing off, exactly as when it is unset:
// no call, no panic, and no request ID on the handler's context.
func TestTypedNilRequestAuditorIsAuditingOff(t *testing.T) {
	var typedNil *derefAuditor
	auth := server.NewAuthenticator(server.SecurityConfig{AuthToken: "static", Audit: typedNil})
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
	if a.request != 2 {
		t.Fatalf("APIRequest called %d times for 2 requests", a.request)
	}
}
