package contract

import (
	"fmt"
	"io"
)

// Code classifies a Service error. The values mirror the gRPC status codes
// the agent identity design assigns, without importing gRPC.
type Code string

// Codes a Service error can carry.
const (
	CodeUnauthenticated    Code = "UNAUTHENTICATED"
	CodePermissionDenied   Code = "PERMISSION_DENIED"
	CodeInvalidArgument    Code = "INVALID_ARGUMENT"
	CodeFailedPrecondition Code = "FAILED_PRECONDITION"
	CodeAlreadyExists      Code = "ALREADY_EXISTS"
	CodeAborted            Code = "ABORTED"
	CodeUnavailable        Code = "UNAVAILABLE"
	CodeInternal           Code = "INTERNAL"
)

// Reason is a design-defined reason code that tells the caller what to do,
// such as opening a new broker session. Reasons are lowercase letters and
// underscores.
type Reason string

// Reasons a Service error can carry. Later work adds the design's other
// reasons as it returns them.
const (
	// ReasonSessionClosed: the broker session is closed; open a new one on the
	// user's next request.
	ReasonSessionClosed Reason = "session_closed"
	// ReasonSessionOwned: the host session's broker session belongs to another
	// owner.
	ReasonSessionOwned Reason = "session_owned"
	// ReasonDenied: the call is not allowed.
	ReasonDenied Reason = "denied"
	// ReasonSVIDExpired: the agent credential has expired; get a new one and
	// retry.
	ReasonSVIDExpired Reason = "svid_expired"
	// ReasonOwnerMismatch: at session open, the access token's company
	// identity is not the owner the caller reported; a pairing bug.
	ReasonOwnerMismatch Reason = "owner_mismatch"
	// ReasonSubjectInvalid: at session open, the access token is not
	// acceptable; refresh it and open once more.
	ReasonSubjectInvalid Reason = "subject_invalid"
	// ReasonTokenUsed: at session open, the access token was already
	// converted; refresh it and open once more.
	ReasonTokenUsed Reason = "token_used"
	// ReasonSignedOut: the user signed out everywhere; stop the run. At
	// session open mecak8s answers it with a 401, so the client signs in
	// again.
	ReasonSignedOut Reason = "signed_out"
	// ReasonUpstreamRevoked: the company IdP revoked the user's sign-in; stop
	// the run. At session open mecak8s answers it with a 401, so the client
	// signs in again.
	ReasonUpstreamRevoked Reason = "upstream_revoked"
	// ReasonOwnerActionRequired: the user must sign in again.
	ReasonOwnerActionRequired Reason = "owner_action_required"
	// ReasonScheduleEnded: the schedule was deleted, so it is never set up
	// again and its runs do not start.
	ReasonScheduleEnded Reason = "schedule_ended"
	// ReasonSetupRequired: a scheduled run's schedule needs setup again, as
	// it changed since setup or its grant's horizon passed; the run does not
	// start. Signing in again would not help, so it is not
	// ReasonOwnerActionRequired.
	ReasonSetupRequired Reason = "setup_required"
	// ReasonNoGrant: the broker session holds no refresh token, so no call
	// can be authorized in it; open the session with an access token.
	ReasonNoGrant Reason = "no_grant"
	// ReasonConsentRequired: the gateway's authorization server needs the
	// user's consent before it issues a token for the call.
	ReasonConsentRequired Reason = "consent_required"
	// ReasonSubjectUnknown: the gateway's authorization server does not know
	// the user, who has never signed in at the gateway; they sign in there,
	// connecting their accounts, and the call is made again with a new
	// authorization. It is not retried with a new ID-JAG.
	ReasonSubjectUnknown Reason = "subject_unknown"
	// ReasonCallEntryMissing: AS-2's token response carries no call entry
	// (step (8a), check 1). The gateway token is discarded; the call fails
	// with CodeInternal and is not retried.
	ReasonCallEntryMissing Reason = "call_entry_missing"
	// ReasonCallEntryMismatch: AS-2's token response carries a call entry
	// other than the one the broker sent (step (8a), check 2). As for
	// ReasonCallEntryMissing.
	ReasonCallEntryMismatch Reason = "call_entry_mismatch"
	// ReasonRecordNotAccepted: the broker's audit sink did not accept, within
	// its deadline, a record the operation waits for, so the operation changed
	// nothing (credentials-and-lifecycle.md, "Error reasons"). What follows
	// depends on the operation:
	//   - an open that converted the request's token fails with
	//     CodeUnauthenticated, as token_used: the token is spent, so the
	//     client refreshes it and opens again (mecak8s answers a repeat of
	//     the same caller's failure within a minute as unavailable instead);
	//   - any other open, an ID-JAG, or a call fails with CodeUnavailable and
	//     is retried as an infrastructure error;
	//   - a new helper's or team member's first registration or delegation
	//     report is not retried: it does not run;
	//   - the root's registration is retried when its run starts, and a
	//     re-registration or a delegation reported again after a reopen on
	//     the agent's next call.
	// Because of the first variant its code is not always Code(), so
	// errors.Is with ReasonError(ReasonRecordNotAccepted, "") misses a
	// converted open: match on the reason, as mecak8s does.
	ReasonRecordNotAccepted Reason = "record_not_accepted"
)

// Code returns the code the design assigns to r.
func (r Reason) Code() Code {
	switch r {
	case ReasonSessionClosed, ReasonSignedOut, ReasonOwnerActionRequired, ReasonNoGrant, ReasonConsentRequired, ReasonSubjectUnknown, ReasonScheduleEnded, ReasonSetupRequired:
		return CodeFailedPrecondition
	case ReasonSessionOwned, ReasonDenied, ReasonOwnerMismatch, ReasonUpstreamRevoked:
		return CodePermissionDenied
	case ReasonSVIDExpired, ReasonSubjectInvalid, ReasonTokenUsed:
		return CodeUnauthenticated
	case ReasonRecordNotAccepted:
		return CodeUnavailable
	default:
		return CodeInternal
	}
}

// RequiresConnection reports whether r is a refusal the user fixes by
// connecting their account at the gateway or approving Mecatl there: AS-2
// does not know them (subject_unknown) or wants their approval
// (consent_required). Nobody is present in a scheduled run to do either, so
// schedule setup leaves out a server that refuses this way, and a scheduled
// run's listing or gateway call that meets one ends the run as needing its
// schedule's owner to act.
func (r Reason) RequiresConnection() bool {
	switch r {
	case ReasonSubjectUnknown, ReasonConsentRequired:
		return true
	default:
		return false
	}
}

// RequiresSignIn reports whether r is a user-wide revocation of the user's
// authority (signed_out, upstream_revoked, owner_action_required): a refreshed
// access token is refused too, so the user signs in again.
func (r Reason) RequiresSignIn() bool {
	switch r {
	case ReasonSignedOut, ReasonUpstreamRevoked, ReasonOwnerActionRequired:
		return true
	default:
		return false
	}
}

// Error is the error every Service call returns. Detail is for diagnostics; it
// never contains credentials.
type Error struct {
	Code   Code
	Reason Reason
	Detail string
	// ScheduleEnd is why a scheduled run's schedule no longer gives it
	// authority, on a refused open naming a schedule: what ended it, where
	// Reason says only what the caller does next, such as
	// ReasonSetupRequired for several ends; empty otherwise.
	ScheduleEnd ScheduleEndCause
}

// ScheduleEndCause is what ended a schedule's authority (audit.md, "Delivery, protection, and reconciliation": the broker
// records each scheduled-run end with its reason). The broker's reason tells
// the caller what to do next and is the same for several ends,
// ReasonSetupRequired among them; the cause tells an investigator which end
// it was.
type ScheduleEndCause string

const (
	// ScheduleEndHorizonReached means the schedule's grant reached its
	// horizon; its owner renews it.
	ScheduleEndHorizonReached ScheduleEndCause = "horizon_reached"
	// ScheduleEndChanged means the schedule changed since setup, in a field
	// its digest covers; its owner sets it up again.
	ScheduleEndChanged ScheduleEndCause = "schedule_changed"
	// ScheduleEndAS1Revoked means AS-1 reported the schedule's grant revoked
	// and the broker recorded no reason of its own for it.
	ScheduleEndAS1Revoked ScheduleEndCause = "as1_revoked"
	// ScheduleEndOwnerRevoked means the schedule's grants were revoked at the
	// broker without a deletion (RevokeSchedule), and it was not set up
	// again since.
	ScheduleEndOwnerRevoked ScheduleEndCause = "owner_revoked"
	// ScheduleEndDeleted means the schedule was deleted.
	ScheduleEndDeleted ScheduleEndCause = "deleted"
)

// NewError returns an *Error. reason may be empty.
func NewError(code Code, reason Reason, detail string) *Error {
	return &Error{Code: code, Reason: reason, Detail: detail}
}

// ReasonError returns an *Error for reason with the code the design assigns.
func ReasonError(reason Reason, detail string) *Error {
	return NewError(reason.Code(), reason, detail)
}

func (e *Error) Error() string {
	msg := "identitybroker: " + string(e.Code)
	if e.Reason != "" {
		msg += " " + string(e.Reason)
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Is reports whether target is an *Error with the same code and, when target
// names one, the same reason, so errors.Is(err, &Error{Code: c}) matches by code.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return t.Code == e.Code && (t.Reason == "" || t.Reason == e.Reason)
}

// Token is a bearer credential: an AS-1 access token, an agent credential, or
// a gateway token. Its value is only available through Value; formatting a
// Token with any verb prints a redacted placeholder.
type Token struct {
	value string
}

// NewToken returns a Token holding value.
func NewToken(value string) Token { return Token{value: value} }

// Value returns the credential. Callers pass it only to the party that
// consumes it, never to logs, events, or the model.
func (t Token) Value() string { return t.value }

// IsZero reports whether t holds no credential.
func (t Token) IsZero() bool { return t.value == "" }

func (t Token) String() string {
	if t.IsZero() {
		return "identitybroker.Token(empty)"
	}
	return "identitybroker.Token(redacted)"
}

// Format prints String for every verb, so no verb reaches the value.
func (t Token) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, t.String())
}
