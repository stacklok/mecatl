package mcpbroker

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/session"
	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// gatewayDeclinedNote is appended to a gateway call's result when the
// gateway sent a request during the call, which was declined.
const gatewayDeclinedNote = "Note: the gateway asked for input during the call; it was declined."

// gatewayOutcome is a gateway call that ended without the gateway's answer to
// the tools/call: code names it in diagnostics and text is the model-visible
// tool error. Whether the call counts as sent follows from its attempts, not
// from the row (see releaseUnlessSent).
type gatewayOutcome struct{ code, text string }

func (o gatewayOutcome) result(id session.ToolCallID) session.ToolResult {
	return session.NewToolError(id, o.text)
}

var (
	outcomeIdentityUnavailable = gatewayOutcome{code: "identity_unavailable", text: "MCP gateway call refused: this agent has no identity for gateway calls (code identity_unavailable)."}
	outcomeNoGrant             = gatewayOutcome{code: "no_grant", text: "MCP gateway call refused: the session holds no sign-in to act on; a new request from the user reopens it with their sign-in (code no_grant)."}
	outcomeSessionClosed       = gatewayOutcome{code: "session_closed", text: "MCP gateway call refused: the session's authority is closed and is not reopened for this call (code session_closed)."}
	outcomeSignedOut           = gatewayOutcome{code: "signed_out", text: "MCP gateway call refused: the user signed out everywhere (code signed_out)."}
	outcomeUpstreamRevoked     = gatewayOutcome{code: "upstream_revoked", text: "MCP gateway call refused: the user's company sign-in was revoked; they must sign in again (code upstream_revoked)."}
	outcomeOwnerAction         = gatewayOutcome{code: "owner_action_required", text: "MCP gateway call refused: the user must sign in again (code owner_action_required)."}
	outcomeDenied              = gatewayOutcome{code: "denied", text: "MCP gateway call denied (code denied)."}
	outcomeConsentRequired     = gatewayOutcome{code: "consent_required", text: "MCP gateway call refused: the gateway requires the user's approval for Mecatl (code consent_required)."}
	outcomeSVIDExpired         = gatewayOutcome{code: "svid_expired", text: "MCP gateway call refused: the agent's identity could not be renewed (code svid_expired)."}
	outcomeUnavailable         = gatewayOutcome{code: "unavailable", text: "MCP gateway call failed: authorization is unavailable; the call was not sent and can be retried (code unavailable)."}
	outcomeInternal            = gatewayOutcome{code: "internal", text: "MCP gateway call failed: internal error; the call was not sent (code internal)."}
	outcomeRefusedArguments    = gatewayOutcome{code: "refused_arguments", text: fmt.Sprintf("MCP gateway call refused: the arguments must be a JSON object of at most %d KiB, representable exactly (no integers beyond ±2^53, invalid Unicode, or duplicate keys, including keys that differ only by case); change them and retry (code refused_arguments).", MaxGatewayArgumentBytes>>10)}
	outcomeSessionNotFound     = gatewayOutcome{code: "gateway_session_not_found", text: "MCP gateway call not run: the gateway session ended before the call (code gateway_session_not_found)."}
	outcomeTokenRejected       = gatewayOutcome{code: "token_rejected", text: "MCP gateway call not run: the gateway rejected the authorization twice (code token_rejected)."}
	outcomeTokenReused         = gatewayOutcome{code: "token_reused", text: "MCP gateway call outcome unknown: the gateway says its authorization was already used for a call, which may have run; it is not retried automatically (code token_reused)."}
	outcomeGatewayRefused      = gatewayOutcome{code: "gateway_refused", text: "MCP gateway call not run: the gateway refused it before running it; it is not retried (code gateway_refused)."}
	outcomeAlreadySent         = gatewayOutcome{code: "already_sent", text: "MCP gateway call refused: this call is already claimed or was sent; automatic replay refused (code already_sent)."}
	outcomeSendOnceFull        = gatewayOutcome{code: "send_once_full", text: "MCP gateway call refused: too many gateway calls are held for this session; the call was not sent (code send_once_full)."}
	outcomeUnknown             = gatewayOutcome{code: "outcome_unknown", text: "MCP gateway call outcome unknown: the call was sent but the gateway's answer does not show whether it ran; it may have run and is not retried automatically (code outcome_unknown)."}
	outcomeToolNotFound        = gatewayOutcome{code: "tool_not_found", text: "MCP gateway call not run: the gateway does not offer this tool to the user now, for example because they have not connected the account its server needs; refreshing the session's MCP tools shows what it offers; it is not retried (code tool_not_found)."}
)

// outcomeConnectionRequired is the tools/call answered with a URL
// elicitation; link is the validated connect link, or empty.
// Shortcut: a missing provider connection (URL elicitation) fails the call closed with its link; removed by #2973 (connecting a provider on demand through the gateway's URL elicitation) and #2592 (mcp_authorization_pending).
// Shortcut: requests the gateway sends during a call are declined; removed by #2821 (asking the user through multi round-trip requests).
func outcomeConnectionRequired(server, link string) gatewayOutcome {
	return connectionRequired("connect your "+server+" account at the gateway", link)
}

// outcomeNeverSignedIn is a call refused because the gateway's
// authorization server does not know the user, who has never signed in at
// the gateway; link is the connect link, or empty. The link is unbound, so
// the text tells the user what being asked again means.
// Shortcut: a user who has never signed in at the gateway ends the call with this tool error carrying the connect link, not the mcp_authorization_pending outcome; removed by #2592.
func outcomeNeverSignedIn(link string) gatewayOutcome {
	return connectionRequired("sign in at the gateway to connect your accounts; if you're asked again, you signed in with a different company account: sign out of it and open the new link", link)
}

// signInOutcome maps the gateway's answer to a call of server's sign-in
// route: a link to connect the server's provider, or,
// once the gateway no longer offers the sign-in, a request to refresh the
// session's tools. connectLink is Mecatl's connect link, which connects
// every provider the user has not connected; it stands in when the gateway
// sends no link of its own. ok is false for any other answer, which maps as
// for any call.
// Shortcut: the gateway answers a sign-in with a tool error and no link, so Mecatl's connect link stands in; removed by #2973 once Mecatl pins a ToolHive release with stacklok/toolhive#7445 and #7436 and turns on the connect entry point.
func signInOutcome(server string, last mcpadapter.GatewayAttempt, connectLink string) (gatewayOutcome, bool) {
	switch {
	case last.Rejection == mcpadapter.GatewayRejectionURLElicitation:
		return outcomeSignInRequired(server, cmp.Or(last.ConnectURL, connectLink)), true
	case last.Rejection == mcpadapter.GatewayRejectionToolNotFound:
		return outcomeAlreadyConnected(server), true
	case last.ToolError():
		// The gateway's needs-authorization answer. A JSON-RPC error, such
		// as one refusing arguments, is not, and maps as for any call.
		return outcomeSignInRequired(server, connectLink), true
	}
	return gatewayOutcome{}, false
}

// outcomeSignInRequired is a call of server's sign-in route that the gateway
// answered with the provider still to connect; link is where the user
// connects it, or empty. It shares connection_required with
// outcomeConnectionRequired, but its remedy differs: the server's tools join
// the session only when its tools are refreshed, so the text asks for a
// refresh, not a retry. The diagnostic's tool name, the server's sign-in
// tool, tells the two apart.
func outcomeSignInRequired(server, link string) gatewayOutcome {
	text := "MCP gateway call not run: the user must connect their " + server + " account at the gateway"
	if link != "" {
		text += ": " + link
	}
	return gatewayOutcome{code: "connection_required", text: text +
		". Once connected, they refresh the session's MCP tools to use the " + server + " tools (code connection_required)."}
}

// outcomeAlreadyConnected is a call of server's sign-in route that the
// gateway refused because it no longer offers that sign-in, as when the user
// has connected the server's provider since the session's tools were listed.
func outcomeAlreadyConnected(server string) gatewayOutcome {
	return gatewayOutcome{code: "already_connected", text: "MCP gateway call not run: the gateway no longer offers a sign-in for " + server +
		", as when the user's account is already connected; refresh the session's MCP tools to use the " + server + " tools (code already_connected)."}
}

func connectionRequired(action, link string) gatewayOutcome {
	text := "MCP gateway call not run: " + action + ", then retry"
	if link != "" {
		text += ": " + link
	}
	return gatewayOutcome{code: "connection_required", text: text + " (code connection_required)."}
}

// outcomeForAuthorization maps an error before any attempt was sent: from
// the argument hash, the credential lookup, AuthorizeCall, or the send-once
// claim. connectLink is the gateway's connect link, or empty.
func outcomeForAuthorization(err error, connectLink string) gatewayOutcome {
	var brokerErr *identitybroker.Error
	switch {
	case errors.Is(err, errNotIJSON), errors.Is(err, errCaseFoldedMembers), errors.Is(err, errArgumentsTooLarge):
		return outcomeRefusedArguments
	case errors.Is(err, ErrAlreadySent):
		return outcomeAlreadySent
	case errors.Is(err, errSendOnceFull):
		return outcomeSendOnceFull
	case errors.Is(err, agentcredential.ErrNoCredential), errors.Is(err, agentcredential.ErrDropped):
		// The acting agent holds no credential: a helper that runs
		// unregistered, or a credential dropped while the call was in flight.
		// The call never falls back to another agent's credential.
		return outcomeIdentityUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		return outcomeUnavailable
	case !errors.As(err, &brokerErr):
		return outcomeInternal
	}
	switch brokerErr.Reason {
	case identitybroker.ReasonNoGrant:
		return outcomeNoGrant
	case identitybroker.ReasonSessionClosed:
		return outcomeSessionClosed
	// Shortcut: owner_action_required is a tool error, not the mcp_owner_action_required outcome, and signed_out, upstream_revoked, and owner_action_required fail the call without stopping the run; removed by #2568 (sign-out and revocation outcomes; the run stops).
	case identitybroker.ReasonSignedOut:
		return outcomeSignedOut
	case identitybroker.ReasonUpstreamRevoked:
		return outcomeUpstreamRevoked
	case identitybroker.ReasonOwnerActionRequired:
		return outcomeOwnerAction
	// Shortcut: consent_required carries no approval link; removed by #2539 (the approval link).
	case identitybroker.ReasonConsentRequired:
		return outcomeConsentRequired
	case identitybroker.ReasonSubjectUnknown:
		// Same code as a missing provider connection; the log's broker_reason
		// tells the two apart.
		return outcomeNeverSignedIn(connectLink)
	case identitybroker.ReasonSVIDExpired:
		return outcomeSVIDExpired
	}
	switch brokerErr.Code {
	case identitybroker.CodePermissionDenied:
		return outcomeDenied
	case identitybroker.CodeUnavailable:
		return outcomeUnavailable
	default:
		return outcomeInternal
	}
}

// outcomeForAttempts maps the last attempt of a call that did not complete;
// retried reports that it was the retry after a rejected token.
func outcomeForAttempts(server string, last mcpadapter.GatewayAttempt, retried bool) gatewayOutcome {
	switch {
	case last.Rejection == mcpadapter.GatewayRejectionTokenReused:
		// The token started a call before this one, so the call it names
		// may have run: never retried with a new token (step (9), check 3).
		return outcomeTokenReused
	case last.Outcome == mcpadapter.GatewayAttemptUnknown:
		return outcomeUnknown
	case last.Rejection == mcpadapter.GatewayRejectionURLElicitation:
		return outcomeConnectionRequired(server, last.ConnectURL)
	case last.Rejection == mcpadapter.GatewayRejectionSessionNotFound:
		return outcomeSessionNotFound
	case last.Rejection == mcpadapter.GatewayRejectionInvalidToken && retried:
		return outcomeTokenRejected
	case last.Rejection == mcpadapter.GatewayRejectionToolNotFound:
		// The vMCP does not route the tool for this user now (step (9),
		// check 3), and did not spend the token.
		return outcomeToolNotFound
	case last.Rejection == mcpadapter.GatewayRejectionDenied:
		// The vMCP refused the call before running it: as one its token does
		// not cover, a broker or MCP client fault, or a tool it does not
		// route for this user (step (9), check 3), or by its own policy
		// (check 4). Not retried.
		return outcomeGatewayRefused
	case last.Rejection == mcpadapter.GatewayRejectionTooLarge && last.Outcome == mcpadapter.GatewayAttemptRefused:
		// A tools/call body the cap on the arguments let through, as with a
		// very long tool name: the gateway refused it unread. A 413 to the
		// handshake is not the arguments' doing, and falls to unavailable.
		return outcomeRefusedArguments
	case last.Rejection == mcpadapter.GatewayRejectionChanged:
		return outcomeInternal
	default:
		// Expired authorization, a failed connection or handshake, or a
		// cancellation before the tools/call was written: not sent.
		return outcomeUnavailable
	}
}

// withDeclinedNote appends gatewayDeclinedNote to res.
func withDeclinedNote(res session.ToolResult) session.ToolResult {
	if res.Content != "" {
		res.Content += "\n\n"
	}
	res.Content += gatewayDeclinedNote
	if len(res.Parts) != 0 {
		res.Parts = append(res.Parts, session.NewTextBlock(gatewayDeclinedNote))
	}
	return res
}
