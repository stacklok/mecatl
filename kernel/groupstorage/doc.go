// Package groupstorage declares the storage authority for resource groups.
//
// A Store adjudicates group leases, permanent membership, the resource-to-group
// index, and fenced history appends together. Claim returns a backend-minted
// monotonic Generation; expiry only makes takeover eligible, and a current
// unreleased generation can renew or append after expiry until a successor
// claims. Callers derive local lease validity from their own clock.
//
// Implementations must preserve monotonic Generation increments and acknowledged
// writes across failures: losing an acknowledged append or lease Claim increment
// breaks history linearity and fencing safety and is a storage contract failure.
// Any future backend with weaker durability must declare that degraded contract
// explicitly rather than silently violating this base contract. This package
// declares no persistence DTO or codec.
package groupstorage
