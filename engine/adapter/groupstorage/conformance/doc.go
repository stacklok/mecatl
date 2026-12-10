// Package conformance exercises groupstorage.Store implementations: lease
// claim, renewal, release, and takeover; generation fencing; permanent
// membership and the resource index; member pagination; and the full
// history.Backend byte contract through Bind. Run is portable to networked
// stores: it advances time only through the harness and never sleeps.
package conformance
