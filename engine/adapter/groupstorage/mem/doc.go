// Package mem provides a process-local reference groupstorage.Store. It keeps
// leases, permanent membership, the resource-to-group index, and history bytes
// under one lock so every fenced append is atomic with its lease and membership
// checks. Nothing survives process loss.
package mem
