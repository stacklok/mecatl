package as1servertest

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

const grantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange" // #nosec G101 -- RFC 8693 grant type URN, not a credential.

// FaultTransport is an http.RoundTripper in front of AS-1's in-process
// transport (as1server.Server.InProcessClient): an
// identityharness.FaultTransport that applies the faults a test queued to
// token exchanges, one fault per exchange in the order queued. It is safe
// for concurrent use.
type FaultTransport struct {
	ft *identityharness.FaultTransport
}

func newFaultTransport(server *as1server.Server) *FaultTransport {
	return &FaultTransport{ft: identityharness.NewExchangeFaultTransport(server.InProcessClient().Transport, server.TokenEndpoint())}
}

// FaultKind is what FaultTransport did to a request.
type FaultKind string

// The fault kinds. FaultNone forwarded the request and returned AS-1's
// response unchanged.
const (
	FaultNone         FaultKind = identityharness.FaultForwarded
	FaultAnswered     FaultKind = identityharness.FaultAnswered
	FaultDropped      FaultKind = identityharness.FaultDropped
	FaultLost         FaultKind = identityharness.FaultLost
	FaultEchoReplaced FaultKind = identityharness.FaultReplaced
)

// Fault is an OAuth error FaultTransport answers instead of AS-1.
type Fault = identityharness.Fault

// ExchangeGrant is an exchange-grant authorization_details entry as AS-1
// echoes it. ExpiresAt is Unix seconds; zero leaves it out.
type ExchangeGrant struct {
	Type               string   `json:"type"`
	IssuableTokenTypes []string `json:"issuable_token_types"`
	ExpiresAt          int64    `json:"expires_at,omitempty"`
}

// Request is a request FaultTransport saw for AS-1's token endpoint.
type Request struct {
	// GrantType is the request's grant_type.
	GrantType string
	// ClientAssertion is the client assertion the request carried; zero when
	// it carried none.
	ClientAssertion identitybroker.Token
	// Fault is what FaultTransport did to the request.
	Fault FaultKind
	// Reached reports whether AS-1 processed the request.
	Reached bool
	// Status is AS-1's HTTP status, zero when it did not process the
	// request. A lost response keeps the status AS-1 answered.
	Status int
	// Code and Reason are AS-1's OAuth error code and the reason code that
	// starts its error_description, empty when absent.
	Code, Reason string
}

// Exchange reports whether r is a token exchange.
func (r Request) Exchange() bool { return r.GrantType == grantTypeTokenExchange }

// Converted reports whether AS-1 converted r's subject token, whether or not
// the response reached the caller.
func (r Request) Converted() bool { return r.Exchange() && r.Reached && r.Status == http.StatusOK }

// Refused reports whether AS-1 refused r.
func (r Request) Refused() bool { return r.Reached && r.Status >= http.StatusBadRequest }

// FailNextExchange makes FaultTransport answer the next token exchange with
// answer without forwarding it.
func (f *FaultTransport) FailNextExchange(answer Fault) {
	f.ft.FailNext(identityharness.KindExchange, answer)
}

// DropNextExchange makes the next token exchange fail without a response and
// without reaching AS-1, as a request lost on its way.
func (f *FaultTransport) DropNextExchange() { f.ft.DropNext(identityharness.KindExchange) }

// LoseNextExchangeResponse forwards the next token exchange and then fails
// it without a response, as a response lost after AS-1 processed the
// request.
func (f *FaultTransport) LoseNextExchangeResponse() {
	f.ft.LoseNextResponse(identityharness.KindExchange)
}

// ReplaceNextExchangeEcho forwards the next token exchange and, if AS-1
// converts it, replaces the echoed authorization_details with echo, or
// removes the member when echo is empty. The grant is still the one AS-1
// granted.
func (f *FaultTransport) ReplaceNextExchangeEcho(echo ...ExchangeGrant) {
	echo = slices.Clone(echo)
	f.ft.ReplaceNextResponse(identityharness.KindExchange, func(body []byte) ([]byte, error) { return replaceEcho(body, echo) })
}

// Pending returns the kinds of the queued faults no token exchange has
// used yet, in the order queued.
func (f *FaultTransport) Pending() []FaultKind {
	var kinds []FaultKind
	for _, k := range f.ft.Pending(identityharness.KindExchange) {
		kinds = append(kinds, FaultKind(k))
	}
	return kinds
}

// Requests returns the requests for the token endpoint, oldest first.
func (f *FaultTransport) Requests() []Request {
	var out []Request
	for _, r := range f.ft.Requests() {
		out = append(out, Request{
			GrantType: r.GrantType, ClientAssertion: identitybroker.NewToken(r.ClientAssertion), Fault: FaultKind(r.Fault),
			Reached: r.Reached, Status: r.Status, Code: r.Code, Reason: r.Reason,
		})
	}
	return out
}

// Conversions returns how many token exchanges AS-1 converted, including any
// whose response was lost.
func (f *FaultTransport) Conversions() int {
	n := 0
	for _, r := range f.Requests() {
		if r.Converted() {
			n++
		}
	}
	return n
}

// Refusals returns the requests AS-1 refused, oldest first.
func (f *FaultTransport) Refusals() []Request {
	var refused []Request
	for _, r := range f.Requests() {
		if r.Refused() {
			refused = append(refused, r)
		}
	}
	return refused
}

// RoundTrip implements http.RoundTripper.
func (f *FaultTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f.ft.RoundTrip(req)
}

// replaceEcho returns the success response body with authorization_details
// replaced by echo, or removed when echo is empty.
func replaceEcho(body []byte, echo []ExchangeGrant) ([]byte, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		return nil, errors.New("as1servertest: AS-1's exchange response is not a JSON object")
	}
	if len(echo) == 0 {
		delete(members, "authorization_details")
	} else {
		raw, err := json.Marshal(echo)
		if err != nil {
			return nil, err
		}
		members["authorization_details"] = raw
	}
	return json.Marshal(members)
}
