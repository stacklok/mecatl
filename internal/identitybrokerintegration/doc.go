// Package identitybrokerintegration holds the identity broker's integration
// tests against the real ToolHive AS-2 and vMCP, which only the root module
// can start (internal/adapter/mcpbroker/mcpbrokertest), and the tests that
// pin the broker's copies of root-module rules to the originals. They live
// in the root module so that the broker module, which the root module and
// outside hosts require, depends on neither the root module nor engine, not
// even from its tests. They observe the broker only through its exported API
// and its records; the broker tests that read its private state stay in
// the broker module, against a fake AS-2.
package identitybrokerintegration
