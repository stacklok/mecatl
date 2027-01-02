// Package anthropic implements a provisional modelexec.Invoker over the Anthropic
// Messages streaming SSE API (POST /v1/messages).
//
// Construct an Invoker with New and With* options. It is env-isolated (never
// reads ANTHROPIC_* environment variables), stateless, and single-attempt (SDK
// retries disabled; wrap with modelresilience for retries). Credentials stay in
// HTTP X-Api-Key headers and are never copied into outcomes, progress,
// evidence, or errors.
//
// When the Invoke context carries a modelexec request identity
// (modelexec.RequestIDFromContext), outbound requests send X-Mecatl-Session-ID
// as a non-authoritative routing and correlation hint, overriding any static
// header from WithRequestOption. On limit stop reasons, incomplete tool_use,
// thinking, and redacted_thinking blocks are omitted so replayed history stays
// valid.
//
// Adapter-owned ModelSettings.Options are authored and read through
// ModelOptions. Signed thinking and redacted_thinking blocks, and conforming
// tool_use IDs (see PrivateKindToolUse), replay through ResponseItem.Private
// under Adapter and PrivateVersion. Closed unsigned thinking with text is kept
// as display-only reasoning without Private and is never replayed.
//
// Invoker implements modelexec.ModelPolicy; NormalizeModelBinding applies
// Invoke's binding checks before commit.
//
// Provisional: isolated kernel-experiment adapter (#3366), not wired into
// agent.Engine or provider/anthropic's port.LLMProvider. Revisit during
// multi-provider integration (#2667): requests containing Media content parts
// fail closed locally with session.InvocationFailureLocal.
package anthropic
