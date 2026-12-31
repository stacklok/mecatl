// Package providerhttp holds the HTTP client guards, base-URL validation, and
// sanitized failure-classification helpers shared by provisional kernel model
// adapters (for example kernel/adapter/provider/openai and
// kernel/adapter/provider/anthropic)
// so they bound and classify upstream traffic identically.
//
// Core entry points cover client/transport protection ([GuardHTTPClient],
// [CapResponseBody], [ValidateBaseURL]), session-affinity header validation
// ([SessionHeaderName], [RootSessionHeaderName], [MaxSessionHeaderBytes],
// [ValidSessionHeaderValue]), and failure/evidence mapping
// ([DefaultFailureMetadata], [ClassifyHTTPStatus], [ParseRetryAfter],
// [ClassifyTransportError], [NewObservedFailure], [CorrelationEvidence],
// [SafeToken]). Provider-specific envelope parsing and overrides stay in each
// adapter.
//
// The package imports only the standard library plus kernel/modelexec and
// kernel/session, never provider SDKs or os. Errors and failure
// explanations it produces are sanitized fixed sentences; see each function for
// its disclosure contract.
//
// Provisional: this surface is not part of the engine compatibility contract
// while the kernel adapters are provisional; revisit with the remaining
// consolidation tracked in #3471.
package providerhttp
