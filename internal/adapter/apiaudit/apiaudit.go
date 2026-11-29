// Package apiaudit records mecak8s's own audit events in Mecatl's AuditEvent
// profile (docs/drafts/agent-identity/audit.md, "AuditEvent profile" and
// "Producers"): each request its API admits or refuses, and each check that
// the caller owns a host session. It writes them through the identity
// broker's audit destination, so one file holds both components' records.
package apiaudit

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// Component is the Component, and the clock, of every event this package
// records; it is the component reported:mecak8s names.
const Component = ib.ComponentMecak8s

// The event types mecak8s records.
const (
	// TypeAPIRequest records one API request: whether the API admitted it,
	// and who it was admitted for. It does not record what the request did.
	TypeAPIRequest = "mecatl_api_request"
	// TypeSessionOwnershipCheck records one check that the caller owns a
	// host session, made for an API request.
	TypeSessionOwnershipCheck = "mecatl_session_ownership_check"
)

// The Target values of mecak8s's events.
const (
	targetTypeAPI     = "api"
	targetTypeSession = "session"
)

// maxTargetBytes bounds a method or path recorded from a request: both come
// from the caller, a refused one included.
const maxTargetBytes = 512

// sourceInProcess is the Source value of an event mecak8s records about its
// own work, as the broker's in-process events: who called is a subject,
// never the source.
const sourceInProcess = "in-process"

// The fixed outcomes of each event type: a request is admitted (success),
// refused (denied), or could not be checked (error); a session ownership
// check passes (success) or fails (denied).
var outcomes = map[string][]string{
	TypeAPIRequest:            {audit.OutcomeSuccess, audit.OutcomeDenied, audit.OutcomeError},
	TypeSessionOwnershipCheck: {audit.OutcomeSuccess, audit.OutcomeDenied},
}

// The Subjects keys each event type records, every one with a provenance
// mark: an API request names the owner (the company identity mecak8s keys
// ownership on), the token's own subject, and the client it was issued to;
// an ownership check names the owner it checked.
var subjectKeys = map[string][]string{
	TypeAPIRequest: {
		ib.SubjectOwnerIssuer, ib.SubjectOwnerID, ib.SubjectUserIssuer, ib.SubjectUserID,
		ib.SubjectUserClientID, ib.SubjectUserClientIssuer,
	},
	TypeSessionOwnershipCheck: {ib.SubjectOwnerIssuer, ib.SubjectOwnerID},
}

// TokenIdentity is the verified access token's own identity: its issuer and
// subject, the client it was issued to, and its token ID, which joins the
// request to the broker's session open that converted the same token. A zero
// field is unavailable.
type TokenIdentity struct {
	Issuer, Subject, ClientID, ID string
}

// Request is one API request at mecak8s's edge.
type Request struct {
	// Transport is "grpc" or "http".
	Transport string
	// Method is the gRPC full method, or the HTTP method.
	Method string
	// Path is the HTTP request path; empty for gRPC.
	Path string
	// Peer is the network address the request came from.
	Peer string
	// Outcome is audit.OutcomeSuccess when the API admitted the request,
	// audit.OutcomeDenied when it refused it, and audit.OutcomeError when it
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

// Origin says where the recorder records: the recording replica and the
// deployment. An empty field is recorded as unavailable. mecak8s has no
// SPIFFE identity of its own, so no trust domain is recorded.
type Origin struct {
	Replica    string
	Deployment string
}

// EventWriter appends one event to the audit destination without waiting
// for it to be synced, as the identity broker's sink does
// (auditsink.Sink.AppendEvent): nothing waits on mecak8s's events.
type EventWriter interface {
	AppendEvent(ctx context.Context, ev *audit.AuditEvent) error
}

// Recorder records mecak8s's events. It never waits on the destination:
// events are queued in order and written one at a time, and one dropped or
// not written is reported to the diagnostics. A nil *Recorder records
// nothing, so callers need not check whether auditing is on.
type Recorder struct {
	origin Origin
	diag   port.Diagnostics
	now    func() time.Time
	queue  *queue
}

// New returns a Recorder writing to w, recorded at origin, reporting events
// it could not write to diag.
func New(w EventWriter, origin Origin, diag port.Diagnostics) *Recorder {
	if w == nil {
		panic("apiaudit: nil destination")
	}
	if diag == nil {
		diag = port.NopDiagnostics{}
	}
	r := &Recorder{origin: origin, diag: diag, now: time.Now}
	r.queue = newQueue(w, r.notWritten)
	return r
}

// Close stops accepting events and writes those queued until ctx ends; each
// left unwritten then is reported to the diagnostics.
func (r *Recorder) Close(ctx context.Context) {
	if r != nil {
		r.queue.close(ctx)
	}
}

// requestKey is the context key of the AuditID of the API request a context
// serves.
type requestKey struct{}

// WithRequest returns ctx carrying auditID, the record of the API request
// it serves, for the events recorded while serving it to reference.
func WithRequest(ctx context.Context, auditID string) context.Context {
	if auditID == "" {
		return ctx
	}
	return context.WithValue(ctx, requestKey{}, auditID)
}

// RequestRecord returns the AuditID of the API request ctx serves; empty
// when ctx serves none, as for the harness's own work.
func RequestRecord(ctx context.Context) string {
	id, _ := ctx.Value(requestKey{}).(string)
	return id
}

// APIRequest records req and returns its AuditID, or "" when r is nil.
func (r *Recorder) APIRequest(req Request) string {
	if r == nil {
		return ""
	}
	target := map[string]string{audit.TargetKeyType: targetTypeAPI, audit.TargetKeyMethod: bounded(req.Method)}
	if req.Path != "" {
		target[audit.TargetKeyEndpoint] = bounded(req.Path)
	}
	subjects := map[string]string{
		ib.SubjectUserIssuer:       req.Token.Issuer,
		ib.SubjectUserID:           req.Token.Subject,
		ib.SubjectUserClientID:     req.Token.ClientID,
		ib.SubjectUserClientIssuer: "",
	}
	if req.Token.ClientID != "" {
		// The client ID is qualified by the authorization server that issued
		// the token.
		subjects[ib.SubjectUserClientIssuer] = req.Token.Issuer
	}
	addOwner(subjects, req.Owner)
	data := apiRequestData{Version: TypeAPIRequest + "/1", Code: req.Code, Transport: req.Transport}
	if req.Token.ID != "" {
		data.AccessToken = &tokenRef{Issuer: req.Token.Issuer, ID: req.Token.ID}
	}
	source := audit.EventSource{Type: audit.SourceTypeNetwork, Value: req.Peer}
	// A request refused before anyone was verified may fill only part of
	// the queue, so a flood of them cannot crowd out the records of
	// admitted requests.
	refusal := req.Owner == nil && req.Outcome != audit.OutcomeSuccess
	return r.record(TypeAPIRequest, req.Outcome, source, subjects, target, data, refusal)
}

// apiRequestData is the Data of a TypeAPIRequest event.
type apiRequestData struct {
	Version   string `json:"version"`
	Code      string `json:"code,omitempty"`
	Transport string `json:"transport"`
	// AccessToken is the verified access token's (iss, jti), never its
	// value; the broker's session open names the token it converted the
	// same way.
	AccessToken *tokenRef `json:"access_token,omitempty"`
}

// tokenRef is a credential's (iss, jti).
type tokenRef struct {
	Issuer string `json:"iss"`
	ID     string `json:"jti"`
}

// SessionOwnership records that the caller of ctx's API request was found
// to own host session hostSessionID, or not. It records nothing for a
// context that serves no API request, such as the harness's own work.
func (r *Recorder) SessionOwnership(ctx context.Context, hostSessionID string, owned bool) {
	request := RequestRecord(ctx)
	if r == nil || request == "" {
		return
	}
	subjects := map[string]string{}
	addOwner(subjects, session.PrincipalFromContext(ctx))
	outcome := audit.OutcomeSuccess
	if !owned {
		outcome = audit.OutcomeDenied
	}
	data := struct {
		Version    string `json:"version"`
		APIRequest string `json:"api_request"`
	}{Version: TypeSessionOwnershipCheck + "/1", APIRequest: request}
	source := audit.EventSource{Type: audit.SourceTypeLocal, Value: sourceInProcess}
	target := map[string]string{audit.TargetKeyType: targetTypeSession, audit.TargetKeyName: bounded(hostSessionID)}
	r.record(TypeSessionOwnershipCheck, outcome, source, subjects, target, data, false)
}

// addOwner sets the owner subjects from p; a nil p leaves them unavailable.
func addOwner(subjects map[string]string, p *session.Principal) {
	subjects[ib.SubjectOwnerIssuer], subjects[ib.SubjectOwnerID] = "", ""
	if p != nil {
		subjects[ib.SubjectOwnerIssuer], subjects[ib.SubjectOwnerID] = p.Issuer, p.Subject
	}
}

// record builds the event and queues it, returning its AuditID; a refusal
// may use only the queue's refusal share. An event that breaks the profile
// is reported, never written.
func (r *Recorder) record(typ, outcome string, source audit.EventSource, subjects, target map[string]string, data any, refusal bool) string {
	id := "rec_" + strings.ToLower(rand.Text())
	ev, err := r.event(id, typ, outcome, source, subjects, target, data)
	if err != nil {
		r.notWritten(typ, id, err)
		return ""
	}
	r.queue.push(ev, refusal)
	return id
}

// event returns the AuditEvent of one mecak8s event, every subject key of
// typ marked: verified when it has a value, since mecak8s verified the token
// it came from, and unavailable otherwise.
func (r *Recorder) event(id, typ, outcome string, source audit.EventSource, subjects, target map[string]string, data any) (*audit.AuditEvent, error) {
	if !slices.Contains(outcomes[typ], outcome) {
		return nil, errOutcome{typ: typ, outcome: outcome}
	}
	present := map[string]string{}
	provenance := map[string]string{}
	for _, k := range subjectKeys[typ] {
		provenance[k] = string(ib.ProvenanceUnavailable)
		if v := subjects[k]; v != "" {
			present[k] = v
			provenance[k] = string(ib.ProvenanceVerified)
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	msg := json.RawMessage(raw)
	at := r.now().UTC()
	ev := audit.NewAuditEventWithID(id, typ, source, outcome, present, Component)
	ev.LoggedAt = at
	ev.Metadata.Extra = map[string]any{
		ib.ExtraProfile:    ib.AuditProfile,
		ib.ExtraProvenance: provenance,
		ib.ExtraOccurredAt: at.Format(time.RFC3339Nano),
		ib.ExtraClock:      Component,
		ib.ExtraReplica:    cmp.Or(r.origin.Replica, string(ib.ProvenanceUnavailable)),
		ib.ExtraDeployment: cmp.Or(r.origin.Deployment, string(ib.ProvenanceUnavailable)),
	}
	ev.WithTarget(target)
	ev.WithData(&msg)
	return ev, nil
}

// notWritten reports an event that was not written. It names the event, never
// its content, which can hold user data.
func (r *Recorder) notWritten(typ, id string, err error) {
	r.diag.Log(context.Background(), port.LevelWarn, "mecak8s audit record not written",
		"type", typ, "audit_id", id, "error", err.Error())
}

// cutMark ends a value bounded cut.
const cutMark = "…"

// bounded returns s, a value the caller chose, as valid UTF-8 of at most
// maxTargetBytes, ending in cutMark when cut.
func bounded(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= maxTargetBytes {
		return s
	}
	cut := maxTargetBytes - len(cutMark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + cutMark
}

// errOutcome is the error of an outcome outside its event type's set.
type errOutcome struct{ typ, outcome string }

func (e errOutcome) Error() string {
	return "outcome " + e.outcome + " is not one of " + e.typ + "'s"
}

// TokenIdentityOf reads the issuer, subject, client, and token ID of
// bearer, an access token the API has just verified. It reads the claims
// without verifying them again, so it must never be given a token the API
// refused, and returns a zero identity for a token that is not a JWT.
func TokenIdentityOf(bearer string) TokenIdentity {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(bearer, claims); err != nil {
		return TokenIdentity{}
	}
	str := func(k string) string { s, _ := claims[k].(string); return s }
	return TokenIdentity{Issuer: str("iss"), Subject: str("sub"), ClientID: str("client_id"), ID: str("jti")}
}
