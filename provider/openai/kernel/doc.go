// Package kernel implements a provisional modelexec.Invoker over the OpenAI
// Responses streaming SSE wire protocol (POST /v1/responses) using
// github.com/openai/openai-go/v4 and provider/ssefilter.
//
// # Provisional status and revisit triggers
//
// This package is an isolated kernel-experiment adapter (#2896), not integrated
// into production agent.Engine, internal/app, or provider/openai's port.LLMProvider.
// Revisit its surface and deferred features during multi-provider adapter
// integration (#2667):
//   - ModelResponse.Private encrypted-reasoning replay is omitted (Private is nil).
//   - Media content parts are not projected; requests containing Media fail closed
//     locally with session.InvocationFailureLocal before any network I/O.
//   - Prompt-cache hints and downstream provider routing metadata are omitted.
//
// # Incomplete responses
//
// On response.incomplete, function_call items whose status is not "completed"
// are omitted: they are wire-truncated, may lack call_id or name, and may carry
// invalid partial JSON arguments that would poison replay on later turns.
// Wire-complete calls (status "completed") are retained in ModelResponse.Items;
// sessionruntime does not execute them because ModelResponse.Terminal is not
// normal, and closes the run with a bulk tool closeout, so a later run replays
// each retained call with a not-invoked result.
//
// # Contracts and guarantees
//
// Wire protocol: stateless requests (store: false, no previous_response_id) with
// SDK retries disabled (max retries = 0) so each Invoke performs at most one
// attempt. Ambient OPENAI_* environment variables are never read; construction
// bypasses openai.NewClient/DefaultClientOptions and installs explicit base URL,
// API key, SSE keepalive filter, and redirect-refusing HTTP transport defaults.
//
// Stop reasons: ModelResponse.ProviderStopReason records "completed" for
// response.completed, "incomplete:<reason>" when response.incomplete supplies an
// ASCII token matching [A-Za-z0-9._-]{1,64}, and bare "incomplete" otherwise
// (dropping unsafe or overlong provider strings).
//
// Ownership and concurrency: Invoker is safe for concurrent Invoke calls across
// sessions. Invoke never mutates its modelrequest.Request input and detaches all
// returned ModelResponse, InvocationFailure, UsageReport, and Progress backing
// buffers from stream storage.
//
// Disclosure safety: credentials stay in adapter memory and HTTP Authorization
// headers; they are never copied into Outcome, Progress, ObservedEvidence,
// Explanation, or returned errors. InvocationFailure.Explanation uses closed
// adapter-authored strings, ObservedEvidence.Detail is omitted (nil), and
// ObservedEvidence.Correlation accepts only safe ASCII identifier tokens
// (1..200 bytes of [A-Za-z0-9._-]). Raw upstream error messages and parameters
// may be inspected privately for context-overflow classification, but are never
// persisted or echoed.
//
// Session correlation: when the Invoke context carries a modelexec request
// identity (modelexec.RequestIDFromContext), each outbound request carries
// X-Mecatl-Session-ID with that Session's identity, overriding any static value
// supplied through WithRequestOption. It is a non-authoritative routing and
// correlation hint, identical across retries of one ModelRequest, and is omitted
// when no identity is present or the value is not valid header text.
// RootSessionID (X-Mecatl-Root-Session-ID) propagation across delegation trees
// is deferred to #2671.
//
// Failure classification and Retry-After: every Failure outcome populates both
// a durable session.InvocationFailure.Class and transient
// modelexec.FailureMetadata (RetryDisposition, ProviderUnhealthy, optional
// RFC 9110 RetryAfter using WithClock or time.Now, HTTPStatus, and
// TransportKind). RetryAfter is attached only for retryable HTTP failures.
//
// Cancellation and timeouts: caller context cancellation or deadline expiry
// always takes precedence over transport/stream errors, closes the stream, and
// returns ctx.Err() directly with a zero Outcome. By default, Invoker installs
// an *http.Client with a 60s ResponseHeaderTimeout and redirect refusal; callers
// supplying WithHTTPClient own their client's timeouts and redirect policy while
// ctx governs per-turn cancellation.
package kernel
