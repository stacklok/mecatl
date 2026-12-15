// Package authserverclient holds the integration tests of the identity
// broker's authserverclient adapter against the real ToolHive AS-2, which
// only the root module can start (internal/adapter/mcpbroker/mcpbrokertest).
// They live in the root module so that the broker module depends on neither
// the root module nor engine, not even from its tests.
package authserverclient
