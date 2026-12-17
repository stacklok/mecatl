// Package sysprincipal names the parts of the explicit system principal that the
// session server reads: the issuer every system principal carries, and the
// subject of the one internal root the server authorizes by name (stale-session
// reconcile). The server never mints a system principal; the root module's
// internal/syscaller does, and takes both values from here so there is one
// source for each.
package sysprincipal

const (
	// Issuer is the synthetic issuer half of a system principal's (iss, sub)
	// identity pair. It is deliberately not a URL: no IdP mints these. The
	// server's edge refuses an external caller that claims it.
	Issuer = "mecatl:internal"
	// StaleSessionReconcileSubject is the subject of the stale-session reconcile
	// root's system principal, the only system caller the server's narrow
	// maintenance seam admits.
	StaleSessionReconcileSubject = "stale-session-reconcile"
)
