// Package chatgpt holds the Sign in with ChatGPT (SIWC) credential core:
// durable host identity, client registrations, token custody through
// credentialbackend, and the store-scoped lock that serializes every mutation.
//
// All state lives under one caller-selected root directory (0700):
//
//   - host.json: the RFC 9278-formatted ext_agent_host_id, retained across logout.
//   - registrations.json: non-secret client registration metadata.
//   - chatgpt-credential-backend.json and the store namespace: token custody,
//     owned by credentialbackend.
//   - .chatgpt-store.lock: the outermost lock. Lock order is always
//     .chatgpt-store.lock, then .chatgpt-store-key.lock (credentialbackend),
//     then the credentialstore per-record lock.
//
// The package is an adjunct adapter: it must not import engine, provider,
// serverkit, or host wiring, and must not log. Callers receive typed errors and
// closed WarningKind values instead.
package chatgpt

// OpenAI endpoints and SIWC protocol constants.
const (
	Issuer                      = "https://auth.openai.com"
	DiscoveryURL                = "https://auth.openai.com/.well-known/openid-configuration"
	AuthorizeEndpoint           = "https://auth.openai.com/api/accounts/authorize"
	TokenEndpoint               = "https://auth.openai.com/api/accounts/oauth/token" // #nosec G101 -- public endpoint URL, not a credential.
	APIBaseURL                  = "https://api.openai.com/v1"
	DynamicRegistrationClientID = "dynamic_agent_client"
	AgentNameHint               = "Mecatl"
	RequiredPlanUsageScope      = "chatgpt.tokens.use.direct"
)

// DefaultScopes are the scopes requested at authorization. Package code always
// clones it (slices.Clone) before use, so mutating it cannot alter a request
// already in flight; callers should still treat it as read-only.
var DefaultScopes = []string{"openid", "profile", "email", "offline_access", "resource.invoke", RequiredPlanUsageScope}
