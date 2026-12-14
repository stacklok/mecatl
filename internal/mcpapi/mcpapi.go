// Package mcpapi holds the plain MCP types that the session server shares with the
// MCP client adapter: the resource, prompt and client-server value objects, and the
// unknown-server sentinel.
//
// It is a leaf. It imports only the standard library, so the server can name these
// types without reaching the MCP SDK, the OAuth stack or the credential store.
// internal/adapter/mcp aliases every type here, so both packages name one type and
// one error value.
package mcpapi

import "errors"

// ErrUnknownServer is returned (wrapped) by the MCP provider routing methods when a
// caller names a server that is not connected. It is a CLIENT error (the name is
// wrong), distinct from a transport/protocol fault on a known server — callers
// at the network surface map it to InvalidArgument, while other faults map to
// Internal/Unavailable.
var ErrUnknownServer = errors.New("mcp: unknown server")

// Resource is the adapter's value-object view of a single resource advertised by
// a remote MCP server. It is deliberately a plain struct (no SDK types) so the
// rest of the harness — and a later gRPC stage — can consume it without taking a
// dependency on the MCP SDK. Server records which connected server owns it.
//
// ReadOnly is always true: a resource is a read; exposing one never mutates the
// server. The field exists so the resource-reading tool can advertise ReadOnly()
// uniformly and so callers do not special-case the concept.
type Resource struct {
	Server      string
	URI         string
	Name        string
	Title       string
	Description string
	MIMEType    string
	Size        int64
	ReadOnly    bool
}

// ResourceContents is the adapter's view of one chunk of a read resource's body.
// Text holds UTF-8 textual content; Blob holds raw binary bytes. Exactly one is
// normally populated per chunk by a well-behaved server. The harness never
// base64-dumps Blob into the model context — readResource summarizes binary
// chunks instead (see flattenResourceContents).
type ResourceContents struct {
	URI      string
	MIMEType string
	Text     string
	Blob     []byte
}

// Prompt is the adapter's value-object view of a prompt template advertised by a
// remote MCP server. Like Resource it carries no SDK types so non-adapter layers
// (and a later gRPC stage) can consume it freely. Server records the owning
// connected server.
type Prompt struct {
	Server      string
	Name        string
	Title       string
	Description string
	Arguments   []PromptArgument
}

// PromptArgument describes a single templating argument a prompt accepts.
type PromptArgument struct {
	Name        string
	Title       string
	Description string
	Required    bool
}

// PromptResult is the adapter's view of an expanded prompt: its optional
// description plus the rendered messages.
type PromptResult struct {
	Description string
	Messages    []PromptMessage
}

// PromptMessage is one role-tagged message of an expanded prompt. Role is the
// MCP role string ("user"/"assistant"); Text is the flattened textual content.
type PromptMessage struct {
	Role string
	Text string
}

// ClientServer is a transport-neutral, client-supplied MCP server entry: the
// discriminant fields (type/command/url) plus the optional per-server headers.
//
// It is deliberately the SHARED shape rather than each surface's own: the ACP
// session/new mcpServers list and the CreateSessionRequest.mcp_servers wire
// field both map INTO it, so both reach the same classifier. A surface that
// grew its own partition function would be the second, divergent validator
// this type exists to prevent.
//
// Command is carried but NEVER executed. It exists so a client that mirrors the
// ACP entry shape (a command-shaped entry with no explicit type) is classified
// as stdio and hard-rejected AS stdio, instead of falling through to the vaguer
// "no recognized transport" arm. mecatl never spawns an MCP server process
// (AGENTS.md: "No stdio MCP, ever").
type ClientServer struct {
	Name    string
	Command string
	URL     string
	Type    string
	Headers map[string]string
}
