// Package resourcegroup provides process-local residency of resources under one
// shared, lease-fenced group authority.
//
// A Manager opens Groups by resolving their groupstorage.Backend and claiming the
// group lease. Concurrent opens of one group coalesce onto a single claim. A
// resident Group renews its lease on an injected Clock and treats its authority
// as valid only until sendTime+LeaseDuration of the last successful Claim or
// Renew, where sendTime is sampled before the call. Losing the lease
// (supersession, release, or local expiry) triggers involuntary teardown bounded
// by ShutdownTimeout.
//
// Domain packages construct resources with the generic Load and Create helpers.
// Concurrent loads of one resource ID coalesce onto one constructor that runs
// to completion under Handle.Context even if all waiters cancel. A loaded
// resource stays resident until its Group shuts down; there is no per-resource
// eviction.
//
// Group.Shutdown drains resident resources concurrently while the lease is still
// renewed, stops renewal, and releases the lease only after a clean drain. Any
// dirty outcome (timeout, resource error, lease loss, expired caller context)
// skips Release and leaves the lease to expire, delaying takeover until the
// backend TTL elapses. Generation fencing on Handle.Backend prevents stale
// history appends after takeover; non-storage effects must stop when
// Handle.Context is canceled.
//
// Lock ordering: Manager.mu and Group.mu are never held together.
package resourcegroup
