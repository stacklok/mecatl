package server

import (
	"context"
	"reflect"

	"github.com/stacklok/mecatl/engine/session"
)

// The audit contract of the server. The server records two things about the
// host sessions it serves, a check that the caller owns a session and a
// session's deletion with its cause, and its edge records each API request it
// admits or refuses. The host supplies the recorder; the server names only
// these interfaces and value types, so it does not depend on any recorder.
//
// Nil rule: nil, and a typed nil pointer stored in an interface, both mean
// auditing is off. The server never relies on a host's pointer being safe to
// call when nil.

// The causes of a host session's deletion.
const (
	// DeletionOwner is a delete the session's owner asked for.
	DeletionOwner = "owner_delete"
	// DeletionRetention is a delete by session retention: the automatic
	// sweep, or a cleanup an API request started.
	DeletionRetention = "retention"
)

// SessionAuditor records what the Service does to a host session. It is
// called by the Service only.
type SessionAuditor interface {
	// SessionOwnership records that the caller of ctx's API request was
	// found to own host session hostSessionID, or not. It records nothing
	// for a context that serves no API request, such as the harness's own
	// work.
	SessionOwnership(ctx context.Context, hostSessionID string, owned bool)
	// SessionDeleted records that a host session was deleted, with its
	// cause. It must not wait for the record to be written.
	SessionDeleted(ctx context.Context, d SessionDeletion)
}

// RequestAuditor records each API request the edge admits or refuses. It is
// called by the Authenticator only, never by the Service.
type RequestAuditor interface {
	// APIRequest records req and returns the record's audit ID.
	APIRequest(req AuditRequest) string
}

// TokenIdentity is the verified access token's own identity, as the
// validator that verified it read it: its issuer and subject, the client it
// was issued to, and its token ID, which joins the request to the broker's
// session open that converted the same token. A zero field is unavailable.
type TokenIdentity struct {
	Issuer, Subject, ClientID, ID string
}

// AuditRequest is one API request at the server's edge.
type AuditRequest struct {
	// Transport is "grpc" or "http".
	Transport string
	// Method is the gRPC full method, or the HTTP method.
	Method string
	// Path is the HTTP request path; empty for gRPC.
	Path string
	// Peer is the network address the request came from.
	Peer string
	// Outcome is the toolhive-core audit outcome "success" when the API
	// admitted the request, "denied" when it refused it, and "error" when it
	// could not check it.
	Outcome string
	// Code is a fixed code saying why the request was refused or could not
	// be checked, such as "expired"; empty when it was admitted.
	Code string
	// Owner is the verified caller sessions are owned by; nil when none.
	Owner *session.Principal
	// Token is the verified access token's own identity.
	Token TokenIdentity
}

// SessionDeletion is one deleted host session.
type SessionDeletion struct {
	// HostSessionID and Incarnation name the deleted host session; a
	// session created again under the same ID has another incarnation.
	HostSessionID string
	Incarnation   string
	// Kind is the session's kind (session.SessionKind), such as main,
	// scheduled, subagent, parallel_branch, or team_member.
	Kind string
	// Owner is the session's owner, as the host stored it when the session
	// was created; nil when the session has none.
	Owner *session.Principal
	// Cause is DeletionOwner or DeletionRetention, and RetentionReason, for
	// a retention delete, the limit that selected it: sessionretention's
	// ReasonAge ("age") or ReasonCap ("cap").
	Cause           string
	RetentionReason string
}

// auditRequestKey is the context key of the audit ID of the API request a
// context serves.
type auditRequestKey struct{}

// WithAuditRequest returns ctx carrying auditID, the record of the API
// request it serves, for the events recorded while serving it to reference.
func WithAuditRequest(ctx context.Context, auditID string) context.Context {
	if auditID == "" {
		return ctx
	}
	return context.WithValue(ctx, auditRequestKey{}, auditID)
}

// WithoutAuditRequest returns ctx serving no API request, for work the server
// owns after accepting one: what it records references no request.
func WithoutAuditRequest(ctx context.Context) context.Context {
	if AuditRequestID(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, auditRequestKey{}, "")
}

// AuditRequestID returns the audit ID of the API request ctx serves; empty
// when ctx serves none, as for the harness's own work.
func AuditRequestID(ctx context.Context) string {
	id, _ := ctx.Value(auditRequestKey{}).(string)
	return id
}

// noSessionAuditor records nothing.
type noSessionAuditor struct{}

func (noSessionAuditor) SessionOwnership(context.Context, string, bool)  {}
func (noSessionAuditor) SessionDeleted(context.Context, SessionDeletion) {}

// auditor returns the Service's session auditor, or one that records nothing
// when auditing is off. A Service built without NewService, as white-box
// tests do, can have a nil Config.Audit, so every use goes through here.
// NewService has already replaced a typed nil with a nil interface.
func (s *Service) auditor() SessionAuditor {
	if s.cfg.Audit == nil {
		return noSessionAuditor{}
	}
	return s.cfg.Audit
}

// nilAuditor returns a, or the nil interface when a is nil or holds a nil
// pointer: both mean auditing is off, and the server must not call a pointer
// whose methods may dereference their receiver.
func nilAuditor[T any](a T) T {
	var zero T
	if isNilInterface(a) {
		return zero
	}
	return a
}

// isNilInterface reports whether v is a nil interface or holds a nil pointer,
// map, slice, channel, function or interface.
func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}
