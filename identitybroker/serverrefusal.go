package identitybroker

import (
	"errors"
	"fmt"
	"strings"
)

// unknownCode stands in for an error code or reason code that is present but
// not one the broker knows, so a server cannot place arbitrary text, such as
// a token, in a refusal.
const unknownCode = "unknown"

// knownErrorCodes are the OAuth error codes the broker may receive from AS-1
// and AS-2: RFC 6749 §5.2 and its server_error and temporarily_unavailable,
// RFC 8693 invalid_target, RFC 9396 invalid_authorization_details, and
// RFC 7009 unsupported_token_type, and AS-2's access_denied (ID-JAG -06
// §4.4.3).
var knownErrorCodes = map[string]bool{
	"invalid_request": true, "invalid_client": true, "invalid_grant": true,
	"unauthorized_client": true, "unsupported_grant_type": true, "invalid_scope": true,
	"server_error": true, "temporarily_unavailable": true,
	"invalid_target":                true,
	"invalid_authorization_details": true,
	"unsupported_token_type":        true,
	"access_denied":                 true,
}

// knownReasons are the reason codes of the design's error reasons
// (docs/drafts/agent-identity/credentials-and-lifecycle.md). AS-1 returns
// only token_used, revoked, parent_revoked, and not_issuable for grants, and
// subject_token_invalid, subject_token_audience, subject_token_source_client,
// subject_token_offline_access, and grant_invalid for the tokens a request
// presents. Since ToolHive v0.66.0 it also returns actor_token_expired,
// approval_required, and denied for the actor token of an ID-JAG exchange, and
// upstream_subject_missing, sub_id_missing, dpop_not_supported, and
// bound_elapsed for its issuance. AS-2 returns subject_unknown, actor_denied,
// and resource_denied with access_denied, and invalid_assertion with
// invalid_grant. svid_expired is the broker's own reason,
// which AS-1 versions before v0.66.0 also sent for an expired actor token;
// subject_invalid,
// owner_mismatch, session_owned, session_closed, schedule_ended,
// setup_required, and no_grant are the broker's own, kept so a server
// sending one is not taken for a configuration fault.
var knownReasons = map[string]bool{
	"subject_invalid": true, "token_used": true, "owner_mismatch": true, "no_grant": true,
	"session_owned": true, "session_closed": true, "signed_out": true,
	"upstream_revoked": true, "schedule_ended": true, "setup_required": true, "owner_action_required": true,
	"revoked": true, "parent_revoked": true, "not_issuable": true,
	"svid_expired": true, "denied": true,
	"consent_required": true, "invalid_assertion": true,
	"subject_token_invalid": true, "subject_token_audience": true,
	"subject_token_source_client": true, "subject_token_offline_access": true,
	"grant_invalid":       true,
	"actor_token_expired": true, "approval_required": true,
	"upstream_subject_missing": true, "sub_id_missing": true,
	"dpop_not_supported": true, "bound_elapsed": true,
	"subject_unknown": true, "actor_denied": true, "resource_denied": true,
}

// configurationFaultReasons are the known reasons that still mean a
// configuration fault or broker bug: a subject token for another audience,
// from a client AS-1 does not accept, or issued without offline_access (the
// signing-in client did not request it), an unknown or expired grant, and an
// ID-JAG issuance AS-1 cannot complete: no upstream subject or sub_id for the
// grant, a DPoP-bound request it does not support, or a grant that expired
// while the actor validator ran, and a gateway policy that does not let the
// broker's client reach the resource (resource_denied). actor_denied is not
// one: it is a denial.
var configurationFaultReasons = map[string]bool{
	"subject_token_audience": true, "subject_token_source_client": true,
	"subject_token_offline_access": true, "grant_invalid": true,
	"upstream_subject_missing": true, "sub_id_missing": true,
	"dpop_not_supported": true, "bound_elapsed": true,
	"resource_denied": true,
}

// transientStatuses are the HTTP statuses ServerRefusal.transient treats as
// retryable whatever the body.
var transientStatuses = map[int]bool{429: true, 502: true, 503: true, 504: true}

// ErrNoResponse reports a token or revocation endpoint request to AS-1 or
// AS-2 that got no response, such as a dropped connection: the server may or
// may not have processed it. Callers may retry once, with a new client
// assertion. At session open the retry resends the same access token: if AS-1
// had converted it, the resend is refused with token_used and the client must
// refresh its access token and open again (design step (3), "Lost
// response"), which applies to a 502 or 504 there too.
var ErrNoResponse = errors.New("identitybroker: no response from the authorization server")

// ErrTransportConfiguration reports a request to AS-1 or AS-2 that failed
// because the connection's configuration is wrong, such as a server
// certificate that does not verify against the configured trust, or because
// a success response could not be decoded, which points at the wrong or an
// incompatible server (see ErrMalformedResponse): a configuration fault, not
// an outage, so it is not retried.
var ErrTransportConfiguration = errors.New("identitybroker: the connection to the authorization server is misconfigured")

// ErrMalformedResponse reports a success response from AS-1 or AS-2 the
// broker cannot decode. The server may have issued a token the broker cannot
// read, so session open closes the session, as for a mismatched answer.
// Errors wrapping it also wrap ErrTransportConfiguration.
var ErrMalformedResponse = errors.New("identitybroker: the authorization server's response could not be decoded")

// ServerRefusal is AS-1's or AS-2's refusal of a token or revocation endpoint
// request: the HTTP status and, from an RFC 6749 §5.2 error body, the error
// code and the reason code that starts error_description (design "Error
// reasons"). Code and Reason are empty when absent and "unknown" when
// present but not a code the broker knows, so a server cannot place
// arbitrary text, such as a token, in the error.
type ServerRefusal struct {
	Status int
	Code   string
	Reason string
}

// NewServerRefusal returns the refusal for status and a response's error and
// error_description members, keeping the code and the leading reason code
// (description "reason" or "reason: text") only when each is known, and
// nothing else.
func NewServerRefusal(status int, code, description string) *ServerRefusal {
	reason, _, _ := strings.Cut(description, ":")
	return &ServerRefusal{Status: status, Code: known(knownErrorCodes, code), Reason: known(knownReasons, reason)}
}

// known returns s when it is in set, "" when it is empty, and "unknown"
// otherwise.
func known(set map[string]bool, s string) string {
	switch {
	case s == "" || set[s]:
		return s
	default:
		return unknownCode
	}
}

func (r *ServerRefusal) Error() string {
	msg := fmt.Sprintf("identitybroker: the authorization server refused the request: HTTP %d", r.Status)
	if c := known(knownErrorCodes, r.Code); c != "" {
		msg += " " + c
	}
	if reason := known(knownReasons, r.Reason); reason != "" {
		msg += " (" + reason + ")"
	}
	return msg
}

// IsConfigurationFault reports whether err is a failure the design's error
// reasons treat as a configuration fault or broker bug (gRPC INTERNAL):
// ErrTransportConfiguration, or a refusal with invalid_client,
// unauthorized_client, or invalid_target, or with the reason
// subject_token_audience, subject_token_source_client, grant_invalid,
// upstream_subject_missing, sub_id_missing, dpop_not_supported,
// bound_elapsed, or resource_denied, or any other refusal without a known reason code. A description that does not
// follow the reason-code convention, such as prose, counts as no reason. A
// transient refusal (see IsUnavailable) never is. A failed client
// authentication is always invalid_client. A caller needing a
// reason-specific outcome, such as an AS-2 invalid_grant with no reason,
// checks the ServerRefusal first. Session open does: AS-1 refuses an access
// token a fresh one could replace with subject_token_invalid, which session
// open reports as subject_invalid; an invalid_request with no reason is a
// broker bug or configuration fault there too (design step (3)).
func IsConfigurationFault(err error) bool {
	if errors.Is(err, ErrTransportConfiguration) {
		return true
	}
	var r *ServerRefusal
	if !errors.As(err, &r) || r.transient() {
		return false
	}
	switch r.Code {
	case "invalid_client", "unauthorized_client", "invalid_target":
		return true
	}
	return configurationFaultReasons[r.Reason] || !knownReasons[r.Reason]
}

// IsUnavailable reports whether err is a retryable infrastructure failure
// (gRPC UNAVAILABLE), not a denial: ErrNoResponse, or a transient refusal.
func IsUnavailable(err error) bool {
	var r *ServerRefusal
	if errors.As(err, &r) {
		return r.transient()
	}
	return errors.Is(err, ErrNoResponse)
}

// transient reports whether the refusal may succeed later, as the design's
// error-reasons table lists: HTTP 503, 429, 502, or 504 whatever the body (a
// rate limit or a proxy's bad or timed-out gateway is not an OAuth refusal),
// or the error code server_error or temporarily_unavailable at any status.
func (r *ServerRefusal) transient() bool {
	return transientStatuses[r.Status] || r.Code == "server_error" || r.Code == "temporarily_unavailable"
}
