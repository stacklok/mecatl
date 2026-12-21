// Package sessiondebug renders kernel session records, snapshots and runtime
// events as human-readable transcripts.
//
// The renderer is opt-in and payload-bearing: its output includes user, model
// and reasoning text, instruction text, tool descriptions, call and tool
// arguments, tool outputs, failure explanations, error text, remote media URIs
// and provider media reference IDs. Use it for
// tests, CLI debugging and explicit operator-authorized inspection; never for
// default production logging, diagnostics, audit, or fmt.Stringer methods. The
// Summary methods on session.RecordView, session.UsageReportView,
// modelexec.Progress and sessionruntime.Event are the metadata-only
// alternative. Opaque provider data, construction recipes, tool argument
// schemas and media bytes are never rendered.
//
// Output is pure and deterministic: it carries no wall-clock or elapsed
// timestamps, so callers prefix their own. Every payload string is rendered as
// a Go-quoted literal, so payload text can never forge additional lines or
// fields. The first line of a record or event is its metadata Summary; payload
// follows on indented lines (or, for streamed progress, appended to that line).
package sessiondebug
