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
// Output is pure and deterministic: it carries no wall-clock timestamps, so
// callers prefix their own; only EventWorkAbandoned carries elapsed time
// (elapsed=<dur>, measured on the runtime's deterministic Clock). Every text
// payload is rendered as a Go-quoted literal (and valid single-line printable
// JSON arguments as compact JSON), so payload text can never forge additional
// lines or fields. Session occurrence IDs omit the repeating "<session>:"
// prefix within transcripts, and headers omit redundant summaries (such as
// untruncated byte counts or tool-name lists) when the full payloads follow.
package sessiondebug
