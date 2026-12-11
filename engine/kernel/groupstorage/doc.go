// Package groupstorage declares the storage authority for resource groups.
//
// A Store adjudicates group leases, permanent membership, the resource-to-group
// index, and fenced history appends together. Claim returns a backend-minted
// monotonic Generation; expiry only makes takeover eligible, and a current
// unreleased generation can renew or append after expiry until a successor
// claims. Callers derive local lease validity from their own clock. Storage
// implementations preserve their own durability guarantees, including possible
// acknowledged-write loss in a Redis failover. This package declares no
// persistence DTO or codec.
package groupstorage
