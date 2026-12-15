package identityharness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	grantJWTBearer     = "urn:ietf:params:oauth:grant-type:jwt-bearer"     // #nosec G101 -- RFC 7523 grant type URN, not a credential.
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange" // #nosec G101 -- RFC 8693 grant type URN, not a credential.
	tokenTypeIDJAG     = "urn:ietf:params:oauth:token-type:id-jag"         // #nosec G101 -- token type URN, not a credential.
)

// GrantKind is the kind of a token endpoint request FaultTransport tells
// apart.
type GrantKind string

// The grant kinds. A request of any other kind, such as a session open's
// token exchange to a NewFaultTransport, is forwarded and recorded with an
// empty kind, and no fault applies to it.
const (
	// KindIDJAG is a token exchange for an ID-JAG (design step (7)).
	KindIDJAG GrantKind = "id_jag"
	// KindRedemption is a JWT-bearer redemption of an ID-JAG (design step (8)).
	KindRedemption GrantKind = "redemption"
	// KindExchange is any token exchange, the only kind a
	// NewExchangeFaultTransport tells apart.
	KindExchange GrantKind = "exchange"
)

// What FaultTransport did to a request, in GrantRequest.Fault.
const (
	FaultForwarded = ""
	FaultAnswered  = "answered"
	FaultDropped   = "dropped"
	FaultLost      = "lost"
	FaultOnNext    = "on_next"
	FaultReplaced  = "replaced"
	// FaultDuplicate is the resubmission DuplicateNext sends.
	FaultDuplicate = "duplicate"
)

// errConnectionClosed is what a dropped request or a lost response returns,
// as a connection closed without a response.
var errConnectionClosed = fmt.Errorf("identityharness: connection closed without a response: %w", io.ErrUnexpectedEOF)

// Fault is an answer FailNext has a FaultTransport return once instead of
// forwarding the request.
type Fault struct {
	// Status is the HTTP status. Zero selects 400.
	Status int
	// Error is the OAuth error code, such as invalid_request or invalid_grant.
	Error string
	// Reason starts error_description, as the design's error reasons do.
	Reason string
}

// FaultTransport is an http.RoundTripper in front of an authorization
// server's transport, such as as1servertest's HTTPClient for AS-1 or an
// in-process client for AS-2. It forwards every request, records each one for the token
// endpoint, and applies the faults a test queued, one per request of the
// fault's kind in the order queued. It is a transport rather than a handler
// wrapper because a lost connection can only be modelled on the caller's
// side: an in-process transport re-raises a handler's panic, such as
// http.ErrAbortHandler, in the caller. It is safe for concurrent use.
type FaultTransport struct {
	next          http.RoundTripper
	tokenEndpoint string
	kind          func(url.Values) GrantKind

	mu       sync.Mutex
	queues   map[GrantKind][]queuedFault
	requests []GrantRequest
}

type queuedFault struct {
	fault   string
	answer  Fault
	fn      func()
	replace func([]byte) ([]byte, error)
}

// NewFaultTransport returns a FaultTransport forwarding to next that
// records and faults requests for tokenEndpoint, telling KindIDJAG and
// KindRedemption apart.
func NewFaultTransport(next http.RoundTripper, tokenEndpoint string) *FaultTransport {
	return newFaultTransport(next, tokenEndpoint, grantKind)
}

// NewExchangeFaultTransport is NewFaultTransport telling only KindExchange
// apart, whatever token the exchange requests.
func NewExchangeFaultTransport(next http.RoundTripper, tokenEndpoint string) *FaultTransport {
	return newFaultTransport(next, tokenEndpoint, func(form url.Values) GrantKind {
		if form.Get("grant_type") == grantTokenExchange {
			return KindExchange
		}
		return ""
	})
}

func newFaultTransport(next http.RoundTripper, tokenEndpoint string, kind func(url.Values) GrantKind) *FaultTransport {
	return &FaultTransport{next: next, tokenEndpoint: tokenEndpoint, kind: kind, queues: make(map[GrantKind][]queuedFault)}
}

// GrantRequest is a token endpoint request FaultTransport saw. The token
// fields are test instrumentation only.
type GrantRequest struct {
	Kind GrantKind
	// GrantType is the request's grant_type.
	GrantType string
	// Fault is what FaultTransport did to the request: FaultForwarded,
	// FaultAnswered, FaultDropped, FaultLost, FaultOnNext, FaultReplaced, or
	// FaultDuplicate.
	Fault string
	// Reached reports whether the server processed the request.
	Reached bool
	// Status is the server's HTTP status, zero when it did not process the
	// request. A lost response keeps the status the server answered.
	Status int
	// Code and Reason are the server's OAuth error code and the reason code
	// that starts its error_description, empty when absent.
	Code, Reason string
	// ClientAssertion, Assertion, and ActorToken are the request's
	// client_assertion, assertion, and actor_token; IssuedToken is the
	// access_token of a success response, even a lost one.
	ClientAssertion, Assertion, ActorToken, IssuedToken string
	// SubjectToken is the request's subject_token: for the broker's ID-JAG
	// exchange, the refresh token of the grant the exchange draws on, so a
	// test can tell which grant a session used without reading the broker's
	// private state. For a session open's exchange it is the access token
	// converted.
	SubjectToken string
	// Operation is the operation_id of the call entry an ID-JAG exchange
	// carries in authorization_details, empty when it carries none or a
	// list entry.
	Operation string
	// AuthorizationDetails is the request's authorization_details parameter,
	// and HasAuthorizationDetails whether the request carried one.
	AuthorizationDetails    string
	HasAuthorizationDetails bool
}

// FailNext answers the next request of kind with answer without forwarding
// it.
func (f *FaultTransport) FailNext(kind GrantKind, answer Fault) {
	f.push(kind, queuedFault{fault: FaultAnswered, answer: answer})
}

// DropNext fails the next request of kind without a response and without
// forwarding it, as a request lost on its way.
func (f *FaultTransport) DropNext(kind GrantKind) {
	f.push(kind, queuedFault{fault: FaultDropped})
}

// ReplaceNextResponse forwards the next request of kind and, if the server
// answers 200, replaces the response body with what replace returns for it.
// Any other answer is returned unchanged and recorded as FaultForwarded.
func (f *FaultTransport) ReplaceNextResponse(kind GrantKind, replace func(body []byte) ([]byte, error)) {
	f.push(kind, queuedFault{fault: FaultReplaced, replace: replace})
}

// LoseNextResponse forwards the next request of kind and then fails it
// without a response, as a response lost after the server processed it.
func (f *FaultTransport) LoseNextResponse(kind GrantKind) {
	f.push(kind, queuedFault{fault: FaultLost})
}

// OnNext runs fn when the next request of kind arrives, before forwarding
// it.
func (f *FaultTransport) OnNext(kind GrantKind, fn func()) {
	f.push(kind, queuedFault{fault: FaultOnNext, fn: fn})
}

// DuplicateNext forwards the next request of kind, returns its answer to
// the caller, and then resubmits the same body, client assertion included,
// recording the second answer as a FaultDuplicate request.
func (f *FaultTransport) DuplicateNext(kind GrantKind) {
	f.push(kind, queuedFault{fault: FaultDuplicate})
}

func (f *FaultTransport) push(kind GrantKind, q queuedFault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queues[kind] = append(f.queues[kind], q)
}

func (f *FaultTransport) pop(kind GrantKind) queuedFault {
	f.mu.Lock()
	defer f.mu.Unlock()
	queue := f.queues[kind]
	if kind == "" || len(queue) == 0 {
		return queuedFault{}
	}
	f.queues[kind] = queue[1:]
	return queue[0]
}

// Pending returns the queued faults of kind no request has used yet, in the
// order queued.
func (f *FaultTransport) Pending(kind GrantKind) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var faults []string
	for _, q := range f.queues[kind] {
		faults = append(faults, q.fault)
	}
	return faults
}

// Requests returns the token endpoint requests, oldest first.
func (f *FaultTransport) Requests() []GrantRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Count returns how many requests of kind the caller sent, not counting
// DuplicateNext's resubmissions.
func (f *FaultTransport) Count(kind GrantKind) int {
	n := 0
	for _, r := range f.Requests() {
		if r.Kind == kind && r.Fault != FaultDuplicate {
			n++
		}
	}
	return n
}

func (f *FaultTransport) record(r GrantRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
}

func grantKind(form url.Values) GrantKind {
	switch form.Get("grant_type") {
	case grantTokenExchange:
		if form.Get("requested_token_type") == tokenTypeIDJAG {
			return KindIDJAG
		}
		return ""
	case grantJWTBearer:
		return KindRedemption
	default:
		return ""
	}
}

// RoundTrip implements http.RoundTripper.
func (f *FaultTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Scheme+"://"+req.URL.Host+req.URL.Path != f.tokenEndpoint || req.Body == nil {
		return f.next.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	form, _ := url.ParseQuery(string(body))
	rec := GrantRequest{
		Kind: f.kind(form), GrantType: form.Get("grant_type"), ClientAssertion: form.Get("client_assertion"), Assertion: form.Get("assertion"),
		ActorToken: form.Get("actor_token"), SubjectToken: form.Get("subject_token"), Operation: entryOperation(form.Get("authorization_details")),
		AuthorizationDetails: form.Get("authorization_details"), HasAuthorizationDetails: form.Has("authorization_details"),
	}
	q := f.pop(rec.Kind)
	rec.Fault = q.fault
	if q.fault == FaultDuplicate {
		// The original goes through unchanged; its resubmission is the fault.
		rec.Fault = FaultForwarded
	}
	switch q.fault {
	case FaultAnswered:
		f.record(rec)
		return oauthErrorResponse(req, q.answer), nil
	case FaultDropped:
		f.record(rec)
		return nil, errConnectionClosed
	case FaultOnNext:
		q.fn()
	}
	// sent is the request as sent, before the answer fills rec in, so a
	// duplicate carries every request field.
	sent := rec
	resp, answer, err := f.forward(req, body, &rec)
	switch {
	case err != nil && q.fault != FaultOnNext:
		// Only OnNext's fault applied before forwarding failed.
		rec.Fault = FaultForwarded
	case q.fault == FaultReplaced && resp.StatusCode == http.StatusOK:
		if answer, err = q.replace(answer); err == nil {
			setBody(resp, answer)
		}
	case q.fault == FaultReplaced:
		rec.Fault = FaultForwarded
	}
	f.record(rec)
	if err != nil {
		return nil, err
	}
	switch q.fault {
	case FaultLost:
		_ = resp.Body.Close()
		return nil, errConnectionClosed
	case FaultDuplicate:
		dup := sent
		dup.Fault = FaultDuplicate
		_, _, _ = f.forward(req, body, &dup)
		f.record(dup)
	}
	return resp, nil
}

// forward sends body to the server as req did and fills rec in from the
// answer, returning the response with its body buffered, and the body.
func (f *FaultTransport) forward(req *http.Request, body []byte, rec *GrantRequest) (*http.Response, []byte, error) {
	inner := req.Clone(req.Context())
	inner.Body = io.NopCloser(bytes.NewReader(body))
	inner.ContentLength = int64(len(body))
	resp, err := f.next.RoundTrip(inner)
	if err != nil {
		return nil, nil, err
	}
	answer, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	rec.Reached, rec.Status = true, resp.StatusCode
	if err != nil {
		return nil, nil, err
	}
	var members struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(answer, &members) == nil {
		if resp.StatusCode >= http.StatusBadRequest {
			rec.Code = members.Error
			rec.Reason, _, _ = strings.Cut(members.Description, ":")
		} else {
			rec.IssuedToken = members.AccessToken
		}
	}
	setBody(resp, answer)
	return resp, answer, nil
}

func setBody(resp *http.Response, body []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// oauthErrorResponse is FaultTransport's answer to req with answer.
func oauthErrorResponse(req *http.Request, answer Fault) *http.Response {
	status := answer.Status
	if status == 0 {
		status = http.StatusBadRequest
	}
	members := map[string]string{}
	if answer.Error != "" {
		members["error"] = answer.Error
	}
	if answer.Reason != "" {
		members["error_description"] = answer.Reason
	}
	body, _ := json.Marshal(members)
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.Header().Set("Cache-Control", "no-store")
	rec.Header().Set("Content-Length", strconv.Itoa(len(body)))
	rec.WriteHeader(status)
	_, _ = rec.Write(body)
	resp := rec.Result()
	resp.Request = req
	return resp
}

// entryOperation returns the operation_id of the first entry of an
// authorization_details value, empty when it has none.
func entryOperation(details string) string {
	var entries []struct {
		OperationID string `json:"operation_id"`
	}
	if json.Unmarshal([]byte(details), &entries) != nil || len(entries) == 0 {
		return ""
	}
	return entries[0].OperationID
}
