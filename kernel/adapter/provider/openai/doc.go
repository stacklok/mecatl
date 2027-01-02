// Package openai implements a provisional modelexec.Invoker over the OpenAI
// Responses streaming SSE API (POST /v1/responses).
//
// Construct an Invoker with New and With* options. It is env-isolated (never
// reads OPENAI_* environment variables), stateless (store: false), and
// single-attempt (SDK retries disabled; wrap with modelresilience for retries).
// Credentials stay in HTTP Authorization headers and are never copied into
// outcomes, progress, evidence, or errors.
//
// When the Invoke context carries a modelexec request identity
// (modelexec.RequestIDFromContext), outbound requests send X-Mecatl-Session-ID
// as a non-authoritative routing and correlation hint, overriding any static
// header from WithRequestOption. On response.incomplete, only completed
// function_call items are retained; truncated calls are omitted.
//
// Adapter-owned ModelSettings.Options are authored and read through
// ModelOptions. Invoker implements modelexec.ModelPolicy; NormalizeModelBinding
// applies Invoke's binding checks before commit.
//
// Each function_call's wire call_id (see PrivateKindFunctionCall) replays
// through ResponseItem.Private under Adapter and PrivateVersion.
//
// Provisional: isolated kernel-experiment adapter (#2896), not wired into
// agent.Engine or provider/openai's port.LLMProvider. Revisit during
// multi-provider integration (#2667): encrypted reasoning replay, prompt-cache
// hints, and X-Mecatl-Root-Session-ID (#2671) are omitted; requests containing
// Media content parts, replayed reasoning items, or malformed private replay
// data fail closed locally with session.InvocationFailureLocal.
package openai
