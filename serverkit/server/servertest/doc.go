// Package servertest holds test fixtures for serverkit/server, like
// net/http/httptest does for net/http: a placement provider and a service
// constructor that bind sessions to an in-memory workspace, the in-memory gRPC
// dial helpers, an in-memory session store with a schedule registry, and a
// contract-level fake of the MCP broker. The brokerfake sub-package holds a fake
// of the broker runtime with a tool catalogue, which does not import the server,
// so the server's white-box tests can use it too.
//
// The fixtures are shared by the server's own tests and by the integration tests
// that live in other packages, so they have exported names. Nothing here is a
// product API: the package is for tests only, production code must not import it,
// and it is not covered by the module's compatibility promise (see the module's
// COMPATIBILITY.md). A member exists only when at least two test files use it;
// small helpers that one or two files need are copied into those files instead.
//
// The package is part of the server's tree and moves with it when the server
// leaves the root module.
package servertest
